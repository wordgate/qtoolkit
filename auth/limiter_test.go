package auth

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/api"
)

// redisEnv is one redis the tests can run against. clock moves time forward and
// is nil on a real server, where a test that needs it is left out.
type redisEnv struct {
	rdb   redis.UniversalClient
	clock func(time.Duration)
	kill  func()
	dump  func() map[string]string // every key and string value, for "no code in redis"
}

// forEachRedis runs fn on miniredis and, when QTOOLKIT_TEST_REDIS is set, on the
// real server too.
func forEachRedis(t *testing.T, fn func(t *testing.T, e redisEnv)) {
	t.Helper()
	t.Run("miniredis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), DialTimeout: 200 * time.Millisecond, ReadTimeout: 200 * time.Millisecond, MaxRetries: -1})
		t.Cleanup(func() { _ = rdb.Close() })
		now := time.Now()
		// miniredis keeps TTLs and the TIME command apart: move both.
		clock := func(d time.Duration) { now = now.Add(d); mr.SetTime(now); mr.FastForward(d) }
		mr.SetTime(now)
		fn(t, redisEnv{rdb: rdb, clock: clock, kill: mr.Close, dump: func() map[string]string {
			out := map[string]string{}
			for _, k := range mr.Keys() {
				if v, err := mr.Get(k); err == nil {
					out[k] = v
				} else {
					out[k] = fmt.Sprint(mr.HGet(k, "nonce"))
				}
			}
			return out
		}})
	})
	if addr := os.Getenv("QTOOLKIT_TEST_REDIS"); addr != "" {
		t.Run("real", func(t *testing.T) {
			rdb := redis.NewClient(&redis.Options{Addr: addr})
			t.Cleanup(func() { _ = rdb.Close() })
			require.NoError(t, rdb.Ping(context.Background()).Err())
			fn(t, redisEnv{rdb: rdb})
		})
	}
}

// uniq keeps tests on a shared real redis apart.
var uniqN atomic.Int64

func uniq(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), uniqN.Add(1))
}

func status(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var e *api.Error
	require.ErrorAs(t, err, &e)
	return e.Code
}

func TestLimiter_EleventhAttempt429(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := NewLimiter(e.rdb)
		acct, ip := uniq("a")+"@x.com", "10.0.0.1"
		for i := 1; i <= 10; i++ {
			require.NoError(t, l.Attempt(context.Background(), acct, ip), "attempt %d", i)
		}
		assert.Equal(t, http.StatusTooManyRequests, status(t, l.Attempt(context.Background(), acct, ip)))
		// Another IP on the same account is a different account+IP counter.
		assert.NoError(t, l.Attempt(context.Background(), acct, "10.0.0.2"))
	})
}

func TestLimiter_IPAndAccountCeilings(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := NewLimiter(e.rdb)
		ctx := context.Background()
		// 100 per IP: 100 different accounts from one address.
		ip := uniq("ip")
		for i := 0; i < 100; i++ {
			require.NoError(t, l.Attempt(ctx, uniq("x")+"@x.com", ip), "ip attempt %d", i+1)
		}
		assert.Equal(t, 429, status(t, l.Attempt(ctx, uniq("x")+"@x.com", ip)))
		// 100 per account: one account from 100 addresses.
		acct := uniq("v") + "@x.com"
		for i := 0; i < 100; i++ {
			require.NoError(t, l.Attempt(ctx, acct, uniq("ip")), "account attempt %d", i+1)
		}
		assert.Equal(t, 429, status(t, l.Attempt(ctx, acct, uniq("ip"))))
	})
}

func TestLimiter_Concurrent(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := NewLimiter(e.rdb)
		acct := uniq("c") + "@x.com"
		var pass, limited atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 100; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				switch err := l.Attempt(context.Background(), acct, "10.0.0.9"); status(t, err) {
				case 0:
					pass.Add(1)
				case http.StatusTooManyRequests:
					limited.Add(1)
				}
			}()
		}
		wg.Wait()
		assert.EqualValues(t, 10, pass.Load())
		assert.EqualValues(t, 90, limited.Load())
	})
}

func TestLimiter_WindowExpires(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if e.clock == nil {
			return // needs a clock we can move
		}
		l := NewLimiter(e.rdb)
		acct, ip := "w@x.com", "10.0.0.1"
		for i := 0; i < 10; i++ {
			require.NoError(t, l.Attempt(context.Background(), acct, ip))
		}
		require.Equal(t, 429, status(t, l.Attempt(context.Background(), acct, ip)))
		e.clock(14 * time.Minute)
		require.Equal(t, 429, status(t, l.Attempt(context.Background(), acct, ip)))
		e.clock(2 * time.Minute)
		assert.NoError(t, l.Attempt(context.Background(), acct, ip))
	})
}

func TestLimiter_WindowStartsAtFirstAttempt(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if e.clock == nil {
			return
		}
		l := NewLimiter(e.rdb)
		require.NoError(t, l.Attempt(context.Background(), "s@x.com", "10.0.0.1"))
		e.clock(10 * time.Minute)
		// Later attempts must not push the window out.
		for i := 0; i < 9; i++ {
			require.NoError(t, l.Attempt(context.Background(), "s@x.com", "10.0.0.1"))
		}
		e.clock(6 * time.Minute)
		assert.NoError(t, l.Attempt(context.Background(), "s@x.com", "10.0.0.1"))
	})
}

func TestLimiter_AccountIsNormalised(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := NewLimiter(e.rdb)
		base := uniq("n") + "@x.com"
		for i := 0; i < 5; i++ {
			require.NoError(t, l.Attempt(context.Background(), " "+base+" ", "10.0.0.1"))
			require.NoError(t, l.Attempt(context.Background(), upper(base), "10.0.0.1"))
		}
		assert.Equal(t, 429, status(t, l.Attempt(context.Background(), base, "10.0.0.1")))
	})
}

func upper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}

func TestLimiter_SucceededClearsOnlyAccountAndIP(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := NewLimiter(e.rdb)
		ctx := context.Background()
		acct, ip := uniq("s")+"@x.com", uniq("ip")
		for i := 0; i < 10; i++ {
			require.NoError(t, l.Attempt(ctx, acct, ip))
		}
		require.Equal(t, 429, status(t, l.Attempt(ctx, acct, ip)))
		require.NoError(t, l.Succeeded(ctx, " "+upper(acct), ip))
		assert.NoError(t, l.Attempt(ctx, acct, ip))

		// The IP and account ceilings keep their counts.
		acct2, ip2 := uniq("s")+"@x.com", uniq("ip")
		for i := 0; i < 99; i++ {
			require.NoError(t, l.Attempt(ctx, uniq("o")+"@x.com", ip2))
		}
		require.NoError(t, l.Attempt(ctx, acct2, ip2)) // IP count is now 100
		require.NoError(t, l.Succeeded(ctx, acct2, ip2))
		assert.Equal(t, 429, status(t, l.Attempt(ctx, uniq("o")+"@x.com", ip2)))
	})
}

func TestLimiter_RedisDown503(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if e.kill == nil {
			rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 100 * time.Millisecond, MaxRetries: -1})
			t.Cleanup(func() { _ = rdb.Close() })
			e = redisEnv{rdb: rdb}
		} else {
			e.kill()
		}
		l := NewLimiter(e.rdb)
		assert.Equal(t, http.StatusServiceUnavailable, status(t, l.Attempt(context.Background(), "d@x.com", "10.0.0.1")))
		assert.Equal(t, http.StatusServiceUnavailable, status(t, l.Succeeded(context.Background(), "d@x.com", "10.0.0.1")))
	})
}

func TestIPKey(t *testing.T) {
	for in, want := range map[string]string{
		"1.2.3.4":                       "1.2.3.4",
		"::ffff:1.2.3.4":                "1.2.3.4",
		"2001:db8:1:2:aaaa:bbbb:cccc:1": "2001:db8:1:2::",
		"2001:db8:1:2::ffff":            "2001:db8:1:2::",
		"2001:DB8:1:3::1":               "2001:db8:1:3::",
		"fe80::1%eth0":                  "fe80::",
		"not an address":                "not an address",
		"":                              "",
	} {
		assert.Equal(t, want, ipKey(in), in)
	}
}

func TestLimiter_IPv6CountsPerSlash64(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := NewLimiter(e.rdb)
		ctx := context.Background()
		net := fmt.Sprintf("2001:db8:%x:%x", time.Now().UnixNano()&0xffff, uniqN.Add(1)&0xffff)
		for i := 0; i < 100; i++ {
			require.NoError(t, l.Attempt(ctx, uniq("x")+"@x.com", fmt.Sprintf("%s::%x", net, i+1)), "attempt %d", i+1)
		}
		assert.Equal(t, 429, status(t, l.Attempt(ctx, uniq("x")+"@x.com", net+":0:0:0:ffff")))
		other := fmt.Sprintf("2001:db8:%x:%x::1", time.Now().UnixNano()&0xffff, uniqN.Add(1)&0xffff)
		assert.NoError(t, l.Attempt(ctx, uniq("x")+"@x.com", other))
	})
}

func TestLimiter_MappedIPv4IsTheSameAddress(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := NewLimiter(e.rdb)
		acct := uniq("m") + "@x.com"
		v4 := fmt.Sprintf("10.%d.%d.7", uniqN.Add(1)%250, time.Now().UnixNano()%250)
		for i := 0; i < 5; i++ {
			require.NoError(t, l.Attempt(context.Background(), acct, v4))
			require.NoError(t, l.Attempt(context.Background(), acct, "::ffff:"+v4))
		}
		assert.Equal(t, 429, status(t, l.Attempt(context.Background(), acct, v4)))
	})
}
