package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/netip"
	"strings"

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

// countScript raises each key by one and starts its window on the first hit.
// ARGV[i] is the window in seconds of KEYS[i]. It returns the new counts.
var countScript = redis.NewScript(`
local out = {}
for i, k in ipairs(KEYS) do
  local n = redis.call('INCR', k)
  if n == 1 then redis.call('EXPIRE', k, ARGV[i]) end
  out[i] = n
end
return out`)

// Limiter counts login attempts in redis.
type Limiter struct{ rdb redis.UniversalClient }

func NewLimiter(rdb redis.UniversalClient) *Limiter { return &Limiter{rdb} }

// normaliseAccount makes one account of "A@x.com " and "a@x.com", and keeps what
// the caller typed out of key names. Only ASCII letters and ASCII spaces are
// folded: strings.ToLower would make U+212A (Kelvin sign) a "k" and U+0130 an
// "i", so a look-alike address would share the record, and the e-mail code,
// of the real one.
func normaliseAccount(account string) string {
	sum := sha256.Sum256([]byte(asciiLower(strings.Trim(account, " \t\r\n"))))
	return hex.EncodeToString(sum[:])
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
	a := normaliseAccount(account)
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
// remove brute-force protection.
func (l *Limiter) Attempt(ctx context.Context, account, ip string) error {
	ai, byIP, byAcct := l.keys(account, ip)
	counts, err := countScript.Run(ctx, l.rdb, []string{ai, byIP, byAcct}, windowShort, windowShort, windowLong).Int64Slice()
	if err != nil || len(counts) != 3 {
		return errLimiterDown
	}
	if counts[0] > limitAccountIP || counts[1] > limitIP || counts[2] > limitAccount {
		return errTooMany
	}
	return nil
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
