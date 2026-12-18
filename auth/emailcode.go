package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/redis/go-redis/v9"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/api"
)

// E-mail code rules, from the design. The model auth/spec/EmailCode.tla
// describes the record and the two scripts.
const (
	codeTTLms    = 10 * 60 * 1000 // life of a code, renewed by issuing again
	codeWindowMs = 10 * 1000      // a used code is accepted once more within this
	codeMaxWrong = 5
	issuePerAcct = 5              // per hour
	issuePerIP   = 20             // per hour
	codePrefix   = "{auth:code}:" // one hash tag: the keys of a call share a cluster slot

	// With a third for each address, whatever one address does, the limit of the account
	// never refuses its user at another address, see auth/spec/CodeLimits.tla.
	checkPerAcct   = 30               // per account, 24 hours
	checkPerAcctIP = checkPerAcct / 3 // per account and IP, 24 hours
	checkPerIP     = 60               // per IP, 1 hour
)

// issueScript keeps a live code (its nonce and its wrong checks) and only
// renews the expiry; an expired, killed or used code gets a new nonce and
// clean counters. It returns the current nonce.
// ARGV: ttl in ms, new nonce, wrong checks that kill.
var issueScript = redis.NewScript(`
local nonce = redis.call('HGET', KEYS[1], 'nonce')
if nonce then
  local wrong = tonumber(redis.call('HGET', KEYS[1], 'wrong')) or 0
  if wrong < tonumber(ARGV[3]) and not redis.call('HGET', KEYS[1], 'used') then
    redis.call('PEXPIRE', KEYS[1], ARGV[1])
    return nonce
  end
end
redis.call('DEL', KEYS[1])
redis.call('HSET', KEYS[1], 'nonce', ARGV[2], 'wrong', 0, 'uses', 0)
redis.call('PEXPIRE', KEYS[1], ARGV[1])
return ARGV[2]`)

// recordScript decides a check and stores the outcome. It looks at the record
// again: gone, replaced (nonce changed) or killed means refused and nothing is
// written; a bare HINCRBY on a record that expired would make a new one without
// an expiry. Returns 1 when the code is accepted. A first use stamps the time
// of redis; one more use is accepted within the window. Using does not renew
// the expiry.
// ARGV: nonce that was read, 1 if the guess was right, wrong checks that kill, window in ms.
var recordScript = redis.NewScript(`
local nonce = redis.call('HGET', KEYS[1], 'nonce')
if not nonce or nonce ~= ARGV[1] then return 0 end
if tonumber(redis.call('HGET', KEYS[1], 'wrong')) >= tonumber(ARGV[3]) then return 0 end
if ARGV[2] ~= '1' then
  redis.call('HINCRBY', KEYS[1], 'wrong', 1)
  return 0
end
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
local used = redis.call('HGET', KEYS[1], 'used')
if not used then
  redis.call('HSET', KEYS[1], 'used', now, 'uses', 1)
  return 1
end
if tonumber(redis.call('HGET', KEYS[1], 'uses')) < 2 and now <= tonumber(used) + tonumber(ARGV[4]) then
  redis.call('HSET', KEYS[1], 'uses', 2)
  return 1
end
return 0`)

// Codes issues and checks six-digit e-mail codes. Redis holds a random nonce per
// account, never the code: the code is an HMAC of account and nonce under
// auth.code_secret, so a redis dump gives no codes.
type Codes struct {
	rdb    redis.UniversalClient
	secret []byte
	prefix string
}

// WithPrefix returns Codes whose accounts all start with prefix, for a service with
// several brands: "brand-a:" gives brand a its own codes and its own limits per
// address. Use one per brand, on the same redis.
func (c *Codes) WithPrefix(prefix string) *Codes {
	d := *c
	d.prefix = prefix
	return &d
}

// NewCodes reads auth.code_secret: base64 that decodes to at least 32 bytes.
func NewCodes(rdb redis.UniversalClient) (*Codes, error) {
	raw := viper.GetString("auth.code_secret")
	if raw == "" {
		return nil, errors.New("auth.code_secret is required")
	}
	secret, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("auth.code_secret must be base64")
	}
	if len(secret) < 32 {
		return nil, errors.New("auth.code_secret must decode to at least 32 bytes")
	}
	return &Codes{rdb: rdb, secret: secret}, nil
}

// codeKey takes the name of a record: the account key, or what slot returns.
func codeKey(a string) string { return codePrefix + "rec:" + a }

// code is the six digits for a record and a nonce.
func (c *Codes) code(a, nonce string) string {
	m := hmac.New(sha256.New, c.secret)
	m.Write([]byte(a + ":" + nonce))
	sum := m.Sum(nil)
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[:4])&0x7fffffff)%1_000_000)
}

// slot is where the handlers keep the code of an account. It counts on the account, so
// all its identities share the limits and nothing about it resets them. The record is
// another one as soon as anything about the account changes: a code that was mailed to
// an identity the account no longer holds, or before the password changed, is then a
// code that was never issued.
func (c *Codes) slot(a Account, ok bool) (acct, rec string) {
	acct = accountKey(c.prefix, counted(a, ok))
	return acct, hashOf(acct, a.ID, a.Identity.Type, a.Identity.Value, a.PasswordHash)
}

// Issue returns the code to mail. The account should be the canonical value the
// service stores for the user (see Attempt): looser spellings get their own
// record and their own limits. Mail the code to the address the service has on
// record for the account, never to the raw input: accounts that differ only in
// ASCII case or surrounding spaces are one account, any other difference is not.
//
// Within its ten minutes, issuing again returns the same code and keeps its
// wrong checks; after a kill or a use it is a new code. 429 past 5 issues per
// account or 20 per IP an hour, 503 if redis fails.
func (c *Codes) Issue(ctx context.Context, account, ip string) (string, error) {
	a := accountKey(c.prefix, account)
	return c.issue(ctx, a, a, ip)
}

// issue counts on acct, an account key, and issues the code of the record rec.
func (c *Codes) issue(ctx context.Context, acct, rec, ip string) (string, error) {
	if err := count(ctx, c.rdb,
		counter{codePrefix + "iss:ip:" + ipKey(ip), 3600, issuePerIP},
		counter{codePrefix + "iss:acct:" + acct, 3600, issuePerAcct}); err != nil {
		return "", err
	}
	fresh := make([]byte, 16)
	if _, err := rand.Read(fresh); err != nil {
		return "", err
	}
	nonce, err := issueScript.Run(ctx, c.rdb, []string{codeKey(rec)}, codeTTLms, hex.EncodeToString(fresh), codeMaxWrong).Text()
	if err != nil || nonce == "" {
		return "", errLimiterDown
	}
	return c.code(rec, nonce), nil
}

// Check accepts a code. A wrong, expired, killed, replaced or never issued code
// is the same 422 {"code":"invalid"}. 429 past 10 checks per account and IP or 30 per
// account a day, or 60 per IP an hour; 503 if redis fails; no answer is given before
// the recording script has run.
func (c *Codes) Check(ctx context.Context, account, ip, code string) error {
	a := accountKey(c.prefix, account)
	return c.check(ctx, a, a, ip, code)
}

// check counts on acct, an account key, and checks the code of the record rec.
func (c *Codes) check(ctx context.Context, acct, rec, ip, code string) error {
	byIP := ipKey(ip)
	if err := count(ctx, c.rdb,
		counter{codePrefix + "chk:ai:" + acct + ":" + byIP, 24 * 3600, checkPerAcctIP},
		counter{codePrefix + "chk:ip:" + byIP, 3600, checkPerIP},
		counter{codePrefix + "chk:acct:" + acct, 24 * 3600, checkPerAcct}); err != nil {
		return err
	}
	nonce, err := c.read(ctx, rec)
	if err != nil {
		return err
	}
	if nonce == "" {
		return errInvalidCode()
	}
	right := subtle.ConstantTimeCompare([]byte(code), []byte(c.code(rec, nonce))) == 1
	ok, err := c.record(ctx, rec, nonce, right)
	if err != nil {
		return err
	}
	if !ok {
		return errInvalidCode()
	}
	return nil
}

func errInvalidCode() error { return api.Invalid("code", "invalid") }

// read is the first half of a check: the nonce of the live record, or "".
func (c *Codes) read(ctx context.Context, a string) (string, error) {
	nonce, err := c.rdb.HGet(ctx, codeKey(a), "nonce").Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	if err != nil {
		return "", errLimiterDown
	}
	return nonce, nil
}

// record is the second half: the script that decides.
func (c *Codes) record(ctx context.Context, a, nonce string, right bool) (bool, error) {
	r := 0
	if right {
		r = 1
	}
	n, err := recordScript.Run(ctx, c.rdb, []string{codeKey(a)}, nonce, r, codeMaxWrong, codeWindowMs).Int()
	if err != nil {
		return false, errLimiterDown
	}
	return n == 1, nil
}
