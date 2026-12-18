package auth

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Security review: a login from another site is refused, but if that happens after
// the limiter has counted, a page on another site can use up the visitor's 100
// attempts (and 20 mail codes) with the visitor's own browser, and nobody behind
// that address can sign in for 15 minutes. Run against the handlers.
func TestReview_AnotherSiteUsesUpTheIPLimit(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		for i := range limitIP + 20 {
			l.password(uniq("x")+"@evil.example", "x", otherSite...)
			l.post("/auth/code", `{"email":"`+uniq("y")+`@evil.example"}`, otherSite...)
			_ = i
		}
		require.Equal(t, 200, l.password("ann@example.com", "the right one", sameSite...).Code, "the visitor's own login")
		require.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`, sameSite...).Code, "the visitor's own code")
	})
}
