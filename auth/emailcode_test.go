package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/api"
)

var sixDigits = regexp.MustCompile(`^[0-9]{6}$`)

func secret(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(b)
}

func newCodes(t *testing.T, e redisEnv) *Codes {
	t.Helper()
	setConfig(t, map[string]any{"code_secret": secret(t, 32)})
	c, err := NewCodes(e.rdb)
	require.NoError(t, err)
	return c
}

// wrongCode is a six-digit code different from code.
func wrongCode(code string) string {
	n, _ := strconv.Atoi(code)
	return fmt.Sprintf("%06d", (n+1)%1_000_000)
}

func requireInvalid(t *testing.T, err error) {
	t.Helper()
	var e *api.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusUnprocessableEntity, e.Code)
	assert.Equal(t, map[string]string{"code": "invalid"}, e.Fields)
}

// needsClock leaves out a test on a real server, where time cannot be moved.
func needsClock(e redisEnv) bool { return e.clock == nil }

func issue(t *testing.T, c *Codes, account string) string {
	t.Helper()
	code, err := c.Issue(context.Background(), account, "10.0.0."+strconv.Itoa(int(uniqN.Add(1)%250)))
	require.NoError(t, err)
	return code
}

func TestNewCodes_Secret(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, tc := range map[string]struct {
			secret string
			ok     bool
		}{
			"missing":    {"", false},
			"31 bytes":   {secret(t, 31), false},
			"not base64": {"this is not base64 !!!!!!!!!!!!!!!!!!!!!!!!!!!!!", false},
			"32 bytes":   {secret(t, 32), true},
			"64 bytes":   {secret(t, 64), true},
		} {
			t.Run(name, func(t *testing.T) {
				setConfig(t, map[string]any{"code_secret": tc.secret})
				_, err := NewCodes(e.rdb)
				if tc.ok {
					require.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), "auth.code_secret")
				if tc.secret != "" {
					assert.NotContains(t, err.Error(), tc.secret)
				}
			})
		}
	})
}

func TestCodes_RoundTrip(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		acct := uniq("r") + "@x.com"
		code := issue(t, c, acct)
		assert.Regexp(t, sixDigits, code)
		require.NoError(t, c.Check(context.Background(), acct, uniq("ip"), code))
	})
}

func TestCodes_LooksLikeSixDigits(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		for i := 0; i < 20; i++ {
			code, err := c.Issue(context.Background(), uniq("f")+"@x.com", "10.9.9."+strconv.Itoa(i))
			require.NoError(t, err)
			assert.Regexp(t, sixDigits, code)
		}
	})
}

func TestCodes_NeverIssuedWrongAndExpiredLookAlike(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		var never, wrong error
		never = c.Check(ctx, uniq("n")+"@x.com", uniq("ip"), "123456")
		acct := uniq("w") + "@x.com"
		wrong = c.Check(ctx, acct, uniq("ip"), wrongCode(issue(t, c, acct)))
		requireInvalid(t, never)
		requireInvalid(t, wrong)
		assert.Equal(t, never.Error(), wrong.Error())
		for _, bad := range []string{"", "12345", "1234567", "abcdef", " 123456"} {
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), bad))
		}
	})
}

func TestCodes_SameCodeWhenIssuedAgain(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		acct := uniq("s") + "@x.com"
		first := issue(t, c, acct)
		for i := 0; i < 3; i++ {
			assert.Equal(t, first, issue(t, c, acct))
		}
	})
}

func TestCodes_IssueAgainGivesFreshTenMinutes(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if needsClock(e) {
			return
		}
		c := newCodes(t, e)
		acct := uniq("t") + "@x.com"
		code := issue(t, c, acct)
		e.clock(6 * time.Minute)
		assert.Equal(t, code, issue(t, c, acct))
		e.clock(6 * time.Minute) // 12 minutes after the first issue
		require.NoError(t, c.Check(context.Background(), acct, uniq("ip"), code))
	})
}

func TestCodes_Expired(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if needsClock(e) {
			return
		}
		c := newCodes(t, e)
		ctx := context.Background()
		before, after := uniq("x1")+"@x.com", uniq("x2")+"@x.com"
		codeBefore, codeAfter := issue(t, c, before), issue(t, c, after)
		e.clock(9*time.Minute + 59*time.Second)
		require.NoError(t, c.Check(ctx, before, uniq("ip"), codeBefore))
		e.clock(2 * time.Second)
		requireInvalid(t, c.Check(ctx, after, uniq("ip"), codeAfter))
	})
}

func TestCodes_IssueKeepsAttempts(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("k") + "@x.com"
		code := issue(t, c, acct)
		for i := 0; i < 3; i++ {
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), wrongCode(code)))
		}
		assert.Equal(t, code, issue(t, c, acct))
		for i := 0; i < 2; i++ {
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), wrongCode(code)))
		}
		// five wrong checks in all: the code is dead although it is the right one
		requireInvalid(t, c.Check(ctx, acct, uniq("ip"), code))
	})
}

func TestCodes_FiveWrongKillsCode(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("f") + "@x.com"
		code := issue(t, c, acct)
		for i := 0; i < 5; i++ {
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), wrongCode(code)))
		}
		requireInvalid(t, c.Check(ctx, acct, uniq("ip"), code))
	})
}

func TestCodes_IssueAfterKillIsNewCodeWithFreshCount(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("g") + "@x.com"
		dead := issue(t, c, acct)
		for i := 0; i < 5; i++ {
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), wrongCode(dead)))
		}
		fresh := issue(t, c, acct)
		for i := 0; i < 4; i++ { // four wrong checks do not kill the new code
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), wrongCode(fresh)))
		}
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), fresh))
	})
}

// A code never gets more than five wrong checks, however many arrive together:
// after nine wrong ones at once, the right code, as the tenth check and still
// inside the limit, is refused as invalid (not as 429). Repeated on many
// accounts to give the interleavings a chance.
func TestCodes_ConcurrentWrongChecks(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		for n := 0; n < 20; n++ {
			acct := uniq("cw") + "@x.com"
			code := issue(t, c, acct)
			var wg sync.WaitGroup
			for i := 0; i < 9; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					assert.Error(t, c.Check(ctx, acct, uniq("ip"), wrongCode(code)))
				}()
			}
			wg.Wait()
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), code))
		}
	})
}

// Using a code does not renew its expiry: nine seconds after a use at 9:55 the
// window is still open, but the code expired at 10:00.
func TestCodes_UseDoesNotProlong(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if needsClock(e) {
			return
		}
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("np") + "@x.com"
		code := issue(t, c, acct)
		e.clock(9*time.Minute + 55*time.Second)
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), code))
		e.clock(9 * time.Second)
		requireInvalid(t, c.Check(ctx, acct, uniq("ip"), code))
	})
}

// A code that expires between the read and the script that records leaves no
// new key behind (a bare HINCRBY would make one without an expiry).
func TestCodes_ExpiryBetweenReadAndRecordLeavesNothing(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if needsClock(e) {
			return
		}
		c := newCodes(t, e)
		ctx := context.Background()
		for _, right := range []bool{true, false} {
			acct := uniq("ex") + "@x.com"
			issue(t, c, acct)
			a := accountKey("", acct)
			nonce, err := c.read(ctx, a)
			require.NoError(t, err)
			require.NotEmpty(t, nonce)
			e.clock(11 * time.Minute)
			ok, err := c.record(ctx, a, nonce, right)
			require.NoError(t, err)
			assert.False(t, ok)
			n, err := e.rdb.Exists(ctx, codeKey(accountKey("", acct))).Result()
			require.NoError(t, err)
			assert.Zero(t, n, "a record without an expiry was left (right=%v)", right)
		}
	})
}

// A check that read the nonce of a code that was replaced before its script ran
// is refused and leaves the new code alone: it neither accepts nor counts.
func TestCodes_ReplacedBetweenReadAndRecordIsRefusedAndNotCounted(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("rp") + "@x.com"
		old := issue(t, c, acct)
		a := accountKey("", acct)
		nonce, err := c.read(ctx, a)
		require.NoError(t, err)
		for i := 0; i < 5; i++ { // kill it, then issue again: a new nonce
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), wrongCode(old)))
		}
		fresh := issue(t, c, acct)

		ok, err := c.record(ctx, a, nonce, true)
		require.NoError(t, err)
		assert.False(t, ok, "the stale check was accepted")
		ok, err = c.record(ctx, a, nonce, false)
		require.NoError(t, err)
		assert.False(t, ok)

		for i := 0; i < 4; i++ { // four wrong checks do not kill the new code, so none was counted from outside
			requireInvalid(t, c.Check(ctx, acct, uniq("ip"), wrongCode(fresh)))
		}
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), fresh))
	})
}

func TestCodes_UsedOnceMoreWithinWindow(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("u") + "@x.com"
		code := issue(t, c, acct)
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), code))
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), code)) // second use, two in total
		requireInvalid(t, c.Check(ctx, acct, uniq("ip"), code))
	})
}

func TestCodes_UsedConcurrentlyPassesTwice(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		acct := uniq("uc") + "@x.com"
		code := issue(t, c, acct)
		var wg sync.WaitGroup
		var ok atomic.Int32
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if c.Check(context.Background(), acct, uniq("ip"), code) == nil {
					ok.Add(1)
				}
			}()
		}
		wg.Wait()
		assert.EqualValues(t, 2, ok.Load())
	})
}

func TestCodes_NotAfterWindow(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if needsClock(e) {
			return
		}
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("nw") + "@x.com"
		code := issue(t, c, acct)
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), code))
		e.clock(9 * time.Second)
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), code)) // still inside 10 seconds
		e.clock(2 * time.Second)
		requireInvalid(t, c.Check(ctx, acct, uniq("ip"), code))

		acct2 := uniq("nw2") + "@x.com"
		code2 := issue(t, c, acct2)
		require.NoError(t, c.Check(ctx, acct2, uniq("ip"), code2))
		e.clock(11 * time.Second)
		requireInvalid(t, c.Check(ctx, acct2, uniq("ip"), code2))
	})
}

func TestCodes_IssueAfterUseIsNewCode(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("ia") + "@x.com"
		old := issue(t, c, acct)
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), old))
		fresh := issue(t, c, acct)
		// The old code ends at once, not after 10 seconds.
		requireInvalid(t, c.Check(ctx, acct, uniq("ip"), old))
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), fresh))
	})
}

func TestCodes_AccountsAreSeparate(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		email := uniq("sep") + "@x.com"
		a, b := "kaitu:"+email, "overleap:"+email
		ca, cb := issue(t, c, a), issue(t, c, b)
		if ca != cb { // one in a million they are equal
			requireInvalid(t, c.Check(ctx, a, uniq("ip"), cb))
			requireInvalid(t, c.Check(ctx, b, uniq("ip"), ca))
		}
		require.NoError(t, c.Check(ctx, a, uniq("ip"), ca))
		require.NoError(t, c.Check(ctx, b, uniq("ip"), cb))
	})
}

func TestCodes_AccountIsNormalised(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		email := uniq("nm") + "@x.com"
		code := issue(t, c, email)
		require.NoError(t, c.Check(context.Background(), " "+strings.ToUpper(email), uniq("ip"), code))
	})
}

func TestCodes_SendAndDayLimits(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		ctx := context.Background()

		t.Run("5 issues per account per hour", func(t *testing.T) {
			c := newCodes(t, e)
			acct := uniq("l1") + "@x.com"
			for i := 0; i < 5; i++ {
				_, err := c.Issue(ctx, acct, uniq("ip"))
				require.NoError(t, err, "issue %d", i+1)
			}
			_, err := c.Issue(ctx, acct, uniq("ip"))
			assert.Equal(t, 429, status(t, err))
			if e.clock != nil {
				e.clock(61 * time.Minute)
				_, err = c.Issue(ctx, acct, uniq("ip"))
				assert.NoError(t, err)
			}
		})

		t.Run("20 issues per IP per hour, IPv6 by /64", func(t *testing.T) {
			c := newCodes(t, e)
			net := fmt.Sprintf("2001:db8:%x:%x", time.Now().UnixNano()&0xffff, uniqN.Add(1)&0xffff)
			for i := 0; i < 20; i++ {
				_, err := c.Issue(ctx, uniq("ip")+"@x.com", fmt.Sprintf("%s::%x", net, i+1))
				require.NoError(t, err, "issue %d", i+1)
			}
			_, err := c.Issue(ctx, uniq("ip")+"@x.com", net+":ffff::1")
			assert.Equal(t, 429, status(t, err))
		})

		t.Run("10 checks per account and IP per day", func(t *testing.T) {
			c := newCodes(t, e)
			acct, ip := uniq("l3")+"@x.com", uniq("ip")
			code := issue(t, c, acct)
			for range 10 {
				// the code dies after five wrong checks; the rest hit a dead one
				requireInvalid(t, c.Check(ctx, acct, ip, wrongCode(code)))
			}
			assert.Equal(t, 429, status(t, c.Check(ctx, acct, ip, code)))
			assert.Equal(t, 422, status(t, c.Check(ctx, acct, uniq("ip"), code)), "another address")
			if e.clock != nil {
				e.clock(24*time.Hour + time.Second)
				assert.Equal(t, 422, status(t, c.Check(ctx, acct, ip, code)))
			}
		})

		t.Run("60 checks per IP per hour", func(t *testing.T) {
			c := newCodes(t, e)
			ip := uniq("ip")
			for i := range 60 {
				require.Equal(t, 422, status(t, c.Check(ctx, uniq("l5"), ip, "123456")), "check %d", i+1)
			}
			assert.Equal(t, 429, status(t, c.Check(ctx, uniq("l5"), ip, "123456")))
			if e.clock != nil {
				e.clock(time.Hour + time.Second)
				assert.Equal(t, 422, status(t, c.Check(ctx, uniq("l5"), ip, "123456")))
			}
		})

		t.Run("30 checks per account per day, from any number of addresses", func(t *testing.T) {
			c := newCodes(t, e)
			acct := uniq("l4") + "@x.com"
			for i := range 30 {
				require.Equal(t, 422, status(t, c.Check(ctx, acct, uniq("ip"), "123456")), "check %d", i+1)
			}
			assert.Equal(t, 429, status(t, c.Check(ctx, acct, uniq("ip"), "123456")))
			if e.clock != nil {
				e.clock(24*time.Hour + time.Second)
				assert.Equal(t, 422, status(t, c.Check(ctx, acct, uniq("ip"), "123456")))
			}
		})
	})
}

func TestCodes_ConcurrentIssueAgreesOnOneCode(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		acct := uniq("ci") + "@x.com"
		var wg sync.WaitGroup
		codes := make([]string, 5)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i], _ = c.Issue(context.Background(), acct, uniq("ip"))
			}()
		}
		wg.Wait()
		for _, code := range codes {
			assert.Equal(t, codes[0], code)
		}
		require.NoError(t, c.Check(context.Background(), acct, uniq("ip"), codes[0]))
	})
}

func TestCodes_RedisHoldsNoCode(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		ctx := context.Background()
		acct := uniq("nc") + "@x.com"
		code := issue(t, c, acct)
		_ = c.Check(ctx, acct, uniq("ip"), wrongCode(code))
		require.NoError(t, c.Check(ctx, acct, uniq("ip"), code))

		h := accountKey("", acct)
		var seen []string
		iter := e.rdb.Scan(ctx, 0, "*"+h+"*", 100).Iterator()
		for iter.Next(ctx) {
			k := iter.Val()
			seen = append(seen, k)
			typ, err := e.rdb.Type(ctx, k).Result()
			require.NoError(t, err)
			switch typ {
			case "string":
				seen = append(seen, e.rdb.Get(ctx, k).Val())
			case "hash":
				for f, v := range e.rdb.HGetAll(ctx, k).Val() {
					seen = append(seen, f, v)
				}
			}
		}
		require.NoError(t, iter.Err())
		require.NotEmpty(t, seen)
		for _, s := range seen {
			assert.NotContains(t, s, code)
			assert.NotContains(t, s, acct)
		}
	})
}

func TestCodes_RedisDown503(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if e.kill == nil {
			return // the miniredis run covers it
		}
		c := newCodes(t, e)
		e.kill()
		_, err := c.Issue(context.Background(), "d@x.com", "10.0.0.1")
		assert.Equal(t, http.StatusServiceUnavailable, status(t, err))
		assert.Equal(t, http.StatusServiceUnavailable, status(t, c.Check(context.Background(), "d@x.com", uniq("ip"), "123456")))
	})
}

// strings.ToLower folds U+212A (Kelvin sign) to "k" and U+0130 to "i": an address
// that only looks like another one would share its code, and the mail for it
// would go to the wrong person. Only ASCII letters are folded.
func TestAccountKey_FoldsOnlyASCII(t *testing.T) {
	assert.Equal(t, accountKey("", "a@x.com"), accountKey("", "  A@X.COM "))
	for _, lookalike := range [][2]string{
		{"victim@g\u0130thub.com", "victim@github.com"},
		{"victim@gith\u212Aub.com", "victim@githkub.com"},
		{"\u212Aevin@x.com", "kevin@x.com"},
		{"\u00C9@x.com", "\u00E9@x.com"},
	} {
		assert.NotEqual(t, accountKey("", lookalike[0]), accountKey("", lookalike[1]), "%q and %q are one account", lookalike[0], lookalike[1])
	}
}

func TestCodes_LookalikeAccountsAreSeparate(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c := newCodes(t, e)
		base := uniq("lk")
		code := issue(t, c, base+"@g\u0130thub.com")
		// nothing was issued for the ASCII address: no code works for it
		requireInvalid(t, c.Check(context.Background(), base+"@github.com", uniq("ip"), code))
		n, err := e.rdb.Exists(context.Background(), codeKey(accountKey("", base+"@github.com"))).Result()
		require.NoError(t, err)
		assert.Zero(t, n)
	})
}

// The typed account is folded first, then combined with the prefix so that the pair
// is unambiguous; the prefix counts exactly as given.
func TestAccountKey_PrefixAndAccountAreSeparate(t *testing.T) {
	assert.Equal(t, accountKey("brand:", "ann@x.com"), accountKey("brand:", "  ANN@x.com "), "spaces and case of the account")
	assert.NotEqual(t, accountKey("Brand:", "ann@x.com"), accountKey("brand:", "ann@x.com"), "the prefix is not folded")
	assert.NotEqual(t, accountKey("x:", "y:ann@x.com"), accountKey("x:y:", "ann@x.com"), "where the prefix ends")
	assert.NotEqual(t, accountKey(" x", "ann@x.com"), accountKey("x", "ann@x.com"), "the prefix is not trimmed")
	assert.NotEqual(t, accountKey("", "x:ann@x.com"), accountKey("x:", "ann@x.com"))
}

// The same for codes and limits: "x:" with "y:ann" is not "x:y:" with "ann".
func TestCodes_PrefixAndAccountAreSeparate(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		c, ctx := newCodes(t, e), context.Background()
		base := uniq("pp")
		code := issue(t, c.WithPrefix("x:"), "y:"+base+"@x.com")
		requireInvalid(t, c.WithPrefix("x:y:").Check(ctx, base+"@x.com", uniq("ip"), code))
		requireInvalid(t, c.WithPrefix("X:").Check(ctx, "y:"+base+"@x.com", uniq("ip"), code))
		assert.NoError(t, c.WithPrefix("x:").Check(ctx, "y:"+base+"@x.com", uniq("ip"), code))
	})
}

func TestLimiter_PrefixAndAccountAreSeparate(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		ctx, ip, base := context.Background(), uniq("ip"), uniq("pl")
		l := NewLimiter(e.rdb)
		for range limitAccountIP {
			require.NoError(t, l.WithPrefix("x:").Attempt(ctx, "y:"+base, ip))
		}
		assert.Equal(t, 429, status(t, l.WithPrefix("x:").Attempt(ctx, "y:"+base, ip)))
		assert.NoError(t, l.WithPrefix("x:y:").Attempt(ctx, base, ip), "prefix x:y: with the account is another one")
		assert.NoError(t, l.WithPrefix("X:").Attempt(ctx, "y:"+base, ip), "X: is another brand than x:")
	})
}
