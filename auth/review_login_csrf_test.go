package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

// Security review: loginPassword and loginCode of the README read a form, call
// SetCookies and have no cross-site check. The README asks for one 100 lines further
// down ("Your login route"), but the snippets are what a service copies. A form on
// another site then signs the visitor in to the attacker's account.
func TestReview_ReadmeLoginAcceptsAnotherSite(t *testing.T) {
	kit, _, _, r := httpKit(t, nil)
	hash, err := HashPassword("attacker's own")
	if err != nil {
		t.Fatal(err)
	}
	// loginPassword of the README; only the limiter is left out, it would let this
	// first attempt through.
	r.POST("/login/password", func(c *gin.Context) {
		ctx, pw := c.Request.Context(), c.PostForm("password")
		ok, err := CheckPassword(pw, hash)
		if err != nil || !ok {
			api.Fail(c, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
			return
		}
		tokens, err := kit.Login(ctx, "attacker")
		if err != nil {
			api.Fail(c, err)
			return
		}
		if err := kit.SetCookies(c, tokens); err != nil {
			api.Fail(c, err)
			return
		}
	})

	r.GET("/login/callback", func(c *gin.Context) { // a social login: the provider sends the visitor here
		tokens, err := kit.Login(c.Request.Context(), "u")
		if err != nil {
			api.Fail(c, err)
			return
		}
		if err := kit.SetCookies(c, tokens); err != nil {
			api.Fail(c, err)
			return
		}
	})

	form := url.Values{"email": {"attacker@evil.example"}, "password": {"attacker's own"}}
	q := httptest.NewRequest("POST", "http://example.com/login/password", strings.NewReader(form.Encode()))
	q.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	q.Header.Set("Origin", "https://evil.example")
	q.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	if n := len(setCookies(w)); w.Code != http.StatusForbidden || n != 0 {
		t.Errorf("a form on https://evil.example got %d and %d session cookies for the attacker's account, want 403 and none", w.Code, n)
	}
}

// A GET from another site (the callback of a social login) and a request without
// Origin and Sec-Fetch-Site (an app, curl) still get cookies.
func TestSetCookies_AllowsGetAndHeaderless(t *testing.T) {
	kit, _, _, r := httpKit(t, nil)
	r.GET("/cb", func(c *gin.Context) {
		tokens, _ := kit.Login(c.Request.Context(), "u")
		if err := kit.SetCookies(c, tokens); err != nil {
			api.Fail(c, err)
		}
	})
	get := httptest.NewRequest("GET", "http://example.com/cb", nil)
	get.Header.Set("Origin", "https://accounts.example")
	get.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, get)
	if n := len(setCookies(w)); n != 2 {
		t.Errorf("cross-site GET: %d cookies, want 2", n)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "http://example.com/login", nil))
	if n := len(setCookies(w)); w.Code != 204 || n != 2 {
		t.Errorf("POST without Origin: %d, %d cookies, want 204 and 2", w.Code, n)
	}
}
