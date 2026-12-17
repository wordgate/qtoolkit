package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/api"
)

// Security review: SetCookies refuses a login from another site, but at the very end:
// the limiter has counted the attempt by then, for the address of the visitor. A page
// on another site can use up the 100 attempts with the browser of whoever opens it,
// and then nobody behind that address can sign in for 15 minutes.
func TestReview_AnotherSiteUsesUpTheIPLimit(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		kit, _, _, _ := httpKit(t, nil)
		limiter := NewLimiter(e.rdb)
		hash, err := HashPassword("the right one")
		require.NoError(t, err)
		r := gin.New()
		require.NoError(t, r.SetTrustedProxies(nil))
		// loginPassword of the README. The password of a missing account is not hashed
		// here, which only saves time.
		r.POST("/login", func(c *gin.Context) {
			ctx, email, pw := c.Request.Context(), c.PostForm("email"), c.PostForm("password")
			if err := limiter.Attempt(ctx, email, c.ClientIP()); err != nil {
				api.Fail(c, err)
				return
			}
			if email != "ann@example.com" {
				api.Fail(c, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
				return
			}
			if ok, err := CheckPassword(pw, hash); err != nil || !ok {
				api.Fail(c, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
				return
			}
			_ = limiter.Succeeded(ctx, email, c.ClientIP())
			tokens, err := kit.Login(ctx, "ann")
			if err != nil {
				api.Fail(c, err)
				return
			}
			if err := kit.SetCookies(c, tokens); err != nil {
				api.Fail(c, err)
			}
		})
		post := func(email, password, site, origin string) int {
			form := url.Values{"email": {email}, "password": {password}}
			q := httptest.NewRequest("POST", "http://example.com/login", strings.NewReader(form.Encode()))
			q.RemoteAddr = "198.51.100.7:4711" // the visitor
			q.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			q.Header.Set("Sec-Fetch-Site", site)
			q.Header.Set("Origin", origin)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, q)
			return w.Code
		}
		require.Equal(t, 200, post("ann@example.com", "the right one", "same-origin", "http://example.com"), "before")
		for i := range 100 {
			post("x"+strings.Repeat("x", i)+"@evil.example", "x", "cross-site", "https://evil.example")
		}
		if code := post("ann@example.com", "the right one", "same-origin", "http://example.com"); code != 200 {
			t.Errorf("after 100 requests that a page on evil.example sent through the visitor's browser, the visitor's own login gets %d, want 200", code)
		}
	})
}
