package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/api"
)

// Security review: the README counts attempts per c.ClientIP(). A Gin engine trusts
// every proxy unless it is told otherwise, so ClientIP is whatever the client writes
// in X-Forwarded-For, and the limit per IP (100 logins in 15 minutes, 20 codes an
// hour) counts nothing. No README, example or comment of the kit says so.

// reviewPost sends a form from one fixed address. forwarded is X-Forwarded-For.
func reviewPost(h http.Handler, path string, form url.Values, forwarded string) int {
	r := httptest.NewRequest("POST", "http://example.com"+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = "203.0.113.9:4444"
	if forwarded != "" {
		r.Header.Set("X-Forwarded-For", forwarded)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestReview_ForwardedForDefeatsTheIPLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		limiter, codes := NewLimiter(e.rdb), newCodes(t, e)
		r := gin.New() // as a service would; gin.Default() is the same here
		// What the README asks for. Take this line out and the test fails: ClientIP is
		// then whatever X-Forwarded-For says.
		require.NoError(t, r.SetTrustedProxies(nil))
		// loginPassword of the README up to the password check, which is not needed:
		// what counts is how many guesses get that far.
		r.POST("/login", func(c *gin.Context) {
			if err := limiter.Attempt(c.Request.Context(), c.PostForm("email"), c.ClientIP()); err != nil {
				api.Fail(c, err)
				return
			}
			api.Fail(c, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
		})
		// sendCode of the README, for accounts that exist.
		r.POST("/code", func(c *gin.Context) {
			if _, err := codes.Issue(c.Request.Context(), "myapp:"+c.PostForm("email"), c.ClientIP()); err != nil {
				api.Fail(c, err)
				return
			}
			api.OK(c, nil)
		})

		for _, tc := range []struct {
			path  string
			limit int
		}{{"/login", limitIP}, {"/code", issuePerIP}} {
			through := func(forwarded func(i int) string) int {
				n, run := 0, uniq("run")
				for i := range tc.limit + 30 {
					form := url.Values{"email": {fmt.Sprintf("%s-%d@example.com", run, i)}}
					if reviewPost(r, tc.path, form, forwarded(i)) != http.StatusTooManyRequests {
						n++
					}
				}
				return n
			}
			require.Equal(t, tc.limit, through(func(int) string { return "" }), "control: the limit works without the header")
			if n := through(func(i int) string { return fmt.Sprintf("198.51.100.%d", i) }); n > tc.limit {
				t.Errorf("%s: %d requests for different accounts from one host got through, the limit is %d", tc.path, n, tc.limit)
			}
		}
	})
}
