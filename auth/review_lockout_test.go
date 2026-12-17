package auth

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Security review: an attempt that the limit of its own address refuses still counts
// against the account. One address gets 10 guesses in 15 minutes, but its 101st
// request uses up the 100 of the account, and the user cannot sign in with the right
// password from anywhere for the rest of the hour.
func TestReview_OneAddressLocksAnAccountForEveryone(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		user := l.ip
		l.ip = "[2001:db8:" + strconv.FormatInt(time.Now().UnixNano()>>10&0xffff, 16) + "::1]" // the attacker
		guesses := 0
		for range limitAccount + 1 {
			if l.password("ann@example.com", "a wrong one").Code == 401 {
				guesses++
			}
		}
		l.ip = user
		assert.Equal(t, 200, l.password("ann@example.com", "the right one").Code, "ann, from another address, after %d guesses", guesses)
	})
}

// The same cause with mail codes: past its 20 codes an hour an address gets nothing
// but 429, and each of these still takes one of the five of whatever account it names.
func TestReview_ARefusedAddressUsesUpTheCodesOfOthers(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.anyone = true
		user := l.ip
		l.ip = "[2001:db8:" + strconv.FormatInt(time.Now().UnixNano()>>10&0xffff, 16) + "::1]" // the attacker
		for range issuePerIP {
			l.post("/auth/code", `{"login":"`+uniq("own")+`@example.net"}`)
		}
		for range issuePerAcct {
			require.Equal(t, 429, l.post("/auth/code", `{"login":"ann@example.com"}`).Code)
		}
		l.ip = user
		assert.Equal(t, 200, l.post("/auth/code", `{"login":"ann@example.com"}`).Code, "ann's first code, from another address")
	})
}

// The same for checking codes: one address that guesses at ann's code must not use up
// her checks of the day.
func TestReview_OneAddressUsesUpTheChecksOfAnother(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if needsClock(e) {
			return
		}
		l := newLoginEnv(t, e)
		user := l.ip
		l.ip = "198.51.100.7" // the attacker
		for range 4 {
			for range 40 {
				l.post("/auth/code/login", `{"login":"ann@example.com","code":"123456"}`)
			}
			e.clock(16 * time.Minute)
		}
		l.ip = user
		require.Equal(t, 200, l.post("/auth/code", `{"login":"ann@example.com"}`).Code)
		m := l.mailed(t)
		w := l.post("/auth/code/login", `{"login":"ann@example.com","code":"`+m.code+`"}`)
		assert.Equal(t, 200, w.Code, "ann, from another address: %s", w.Body.String())
	})
}

// One address that tries one code at each of many accounts.
func TestReview_OneAddressGuessesAtManyAccounts(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		refused := 0
		for range 200 {
			if l.post("/auth/code/login", `{"login":"`+uniq("x")+`@example.com","code":"123456"}`).Code == 429 {
				refused++
			}
		}
		assert.Positive(t, refused, "200 guesses in a row from one address")
	})
}
