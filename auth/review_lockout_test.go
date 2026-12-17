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
			l.post("/auth/code", `{"email":"`+uniq("own")+`@example.net"}`)
		}
		for range issuePerAcct {
			require.Equal(t, 429, l.post("/auth/code", `{"email":"ann@example.com"}`).Code)
		}
		l.ip = user
		assert.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`).Code, "ann's first code, from another address")
	})
}
