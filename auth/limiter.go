package auth

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/wordgate/qtoolkit/api"
)

// Login limits, from the design: counted before the password is checked.
const (
	limitAccountIP   = 10  // per account and IP, 15 minutes
	limitIP          = 100 // per IP, 15 minutes
	limitAccount     = 100 // per account, 1 hour
	windowShort      = 15 * 60
	windowLong       = 60 * 60
	limiterKeyPrefix = "{auth:limit}:" // one hash tag: all keys of a call share a cluster slot
)

// countScript counts the keys in order and stops at the first one that is over its
// limit, so a request that one limit refuses is not counted against the limits
// behind it. KEYS[i] has its window in seconds in ARGV[2i-1] and its limit in
// ARGV[2i]; a key's window starts on its first hit. It returns 0, or the
// position of the key that refused.
var countScript = redis.NewScript(`
for i, k in ipairs(KEYS) do
  local n = redis.call('INCR', k)
  if n == 1 then redis.call('EXPIRE', k, ARGV[2*i-1]) end
  if n > tonumber(ARGV[2*i]) then return i end
end
return 0`)

// counter is one limit: the key, its window in seconds and how many hits it allows.
type counter struct {
	key    string
	window int
	limit  int
}

// count runs the counters in order, see countScript: a 429 when one is over its
// limit, a 503 when redis cannot be reached (an outage must not remove brute-force
// protection).
func count(ctx context.Context, rdb redis.UniversalClient, cs ...counter) error {
	keys, args := make([]string, len(cs)), make([]any, 0, 2*len(cs))
	for i, c := range cs {
		keys[i] = c.key
		args = append(args, c.window, c.limit)
	}
	refused, err := countScript.Run(ctx, rdb, keys, args...).Int()
	if err != nil {
		return errLimiterDown
	}
	if refused != 0 {
		return errTooMany
	}
	return nil
}

// Limiter counts in redis: login attempts with Attempt, anything else with Allow.
type Limiter struct {
	rdb    redis.UniversalClient
	prefix string
}

func NewLimiter(rdb redis.UniversalClient) *Limiter { return &Limiter{rdb: rdb} }

// WithPrefix returns a Limiter whose accounts all belong to prefix, for a service
// with several brands: one per brand, on the same redis, gives each brand its own
// counters per account, the same meaning as Codes.WithPrefix. The counter per IP
// stays shared by all brands. The prefix counts exactly as given.
func (l *Limiter) WithPrefix(prefix string) *Limiter {
	d := *l
	d.prefix = prefix
	return &d
}

// accountKey is what an account counts as: the typed account is folded first,
// then combined with the prefix so that no two pairs give the same key ("x:" with
// "y:ann" is not "x:y:" with "ann"), and the result is hashed, which keeps what the caller typed out of key names. Only ASCII
// letters and ASCII spaces are folded: strings.ToLower would make U+212A (Kelvin
// sign) a "k" and U+0130 an "i", so a look-alike address would share the record,
// and the e-mail code, of the real one. The prefix is not folded at all.
func accountKey(prefix, account string) string {
	return hashOf(prefix, asciiLower(strings.Trim(account, " \t\r\n")))
}

// hashOf hashes the parts, each with its length, so that no other parts give the same.
func hashOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ipKey is what an address counts as: IPv4 (also in ::ffff: form) by its full
// address, IPv6 by its /64, since one user usually holds a whole /64. A string
// that is not an address is used as it is.
func ipKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.WithZone("").Unmap()
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.Addr().String()
	}
	return a.String()
}

func (l *Limiter) keys(account, ip string) (accountIP, byIP, byAccount string) {
	a := accountKey(l.prefix, account)
	ip = ipKey(ip)
	return limiterKeyPrefix + "ai:" + a + ":" + ip, limiterKeyPrefix + "ip:" + ip, limiterKeyPrefix + "acct:" + a
}

var errTooMany = api.NewError(http.StatusTooManyRequests, "too many attempts, try again later")
var errLimiterDown = api.NewError(http.StatusServiceUnavailable, "service unavailable")

// The account of Attempt, Succeeded, Issue and Check should be the value the
// service stores for the user (the canonical address or the user ID), not what
// was typed: counters are keyed on the account folded by ASCII case and ASCII
// surrounding spaces only. If the service finds users with a looser rule (an
// accent-insensitive collation, Unicode normalisation), spellings that rule
// treats as one user would each get their own counters. Look the user up first,
// or normalise the input as the lookup does, and pass the result.
//
// Attempt counts one login attempt and fails with a 429 when any of the three
// limits is passed, or a 503 when redis cannot be reached: an outage must not
// remove brute-force protection. The limits are counted in the order account and
// IP, IP, account, and stop at the first that refuses: an address that is over its
// own limit does not use up the hundred of the account.
func (l *Limiter) Attempt(ctx context.Context, account, ip string) error {
	ai, byIP, byAcct := l.keys(account, ip)
	return count(ctx, l.rdb,
		counter{ai, windowShort, limitAccountIP},
		counter{byIP, windowShort, limitIP},
		counter{byAcct, windowLong, limitAccount})
}

// Allow counts one use of key and fails with a 429 when there were more than limit in
// the window, or a 503 when redis cannot be reached. The window starts with the first
// use and ends as a whole, so around its end up to twice the limit can pass. The key
// is the service's own, such as "invite:" and the user ID: it counts exactly as given,
// within the limiter's prefix, and shares nothing with the login limits. The same key
// with another window is another counter.
func (l *Limiter) Allow(ctx context.Context, key string, limit int, window time.Duration) error {
	seconds := int(window / time.Second)
	if seconds < 1 {
		return errors.New("auth: the window of Allow is at least one second")
	}
	return count(ctx, l.rdb, counter{limiterKeyPrefix + "use:" + strconv.Itoa(seconds) + ":" + hashOf(l.prefix, key), seconds, limit})
}

// Succeeded clears the account+IP counter after a good login. The IP and
// account counters stay, so a stolen password cannot reset them.
func (l *Limiter) Succeeded(ctx context.Context, account, ip string) error {
	ai, _, _ := l.keys(account, ip)
	if err := l.rdb.Del(ctx, ai).Err(); err != nil {
		return errLimiterDown
	}
	return nil
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
