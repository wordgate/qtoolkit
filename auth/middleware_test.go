package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mwSetup configures an issuing service (extra overrides or adds auth.* keys)
// and returns its verifier and a signer for tokens it accepts.
func mwSetup(t *testing.T, extra map[string]any) (*Verifier, *keys) {
	t.Helper()
	cfg := issuerConfig(t, "k1", keySpec{"k1", newECKey(t)})
	for k, v := range extra {
		cfg[k] = v
	}
	k := mustKeys(t, cfg)
	v, err := NewVerifier()
	require.NoError(t, err)
	return v, k
}

func tokenFor(t *testing.T, k *keys, user string, mods ...func(*Principal)) string {
	t.Helper()
	p := Principal{UserID: user, SessionID: "s-" + user, AuthTime: time.Now()}
	for _, m := range mods {
		m(&p)
	}
	return k.mustSign(t, p, time.Now())
}

// engine serves GET and POST /x behind mw; the handler says who the request acts for.
func engine(mw ...gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h := func(c *gin.Context) {
		p, ok := From(c.Request.Context())
		c.JSON(200, gin.H{"user": p.UserID, "has": ok})
	}
	r.GET("/x", append(mw, h)...)
	r.POST("/x", append(mw, h)...)
	return r
}

type call struct {
	method  string
	bearer  string // sent as Authorization: Bearer
	header  map[string]string
	cookies map[string]string
}

func (cl call) do(h http.Handler) *httptest.ResponseRecorder {
	if cl.method == "" {
		cl.method = "GET"
	}
	req := httptest.NewRequest(cl.method, "http://example.com/x", nil)
	if cl.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+cl.bearer)
	}
	for k, v := range cl.header {
		req.Header.Set(k, v)
	}
	for k, v := range cl.cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func body(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m), w.Body.String())
	return m
}

func accessCookie() string { a, _ := cookieNames(""); return a }

func TestRequired_Envelope401(t *testing.T) {
	v, k := mwSetup(t, nil)
	h := engine(v.Required())
	bad := map[string]call{
		"no token":          {},
		"garbage token":     {bearer: "not-a-jwt"},
		"wrong scheme":      {header: map[string]string{"Authorization": "Basic dTpw"}},
		"empty bearer":      {header: map[string]string{"Authorization": "Bearer "}},
		"two words":         {header: map[string]string{"Authorization": "Bearer a b"}},
		"empty cookie":      {cookies: map[string]string{accessCookie(): ""}},
		"garbage in cookie": {cookies: map[string]string{accessCookie(): "x.y.z"}},
	}
	for name, cl := range bad {
		t.Run(name, func(t *testing.T) {
			w := cl.do(h)
			assert.Equal(t, 401, w.Code)
			assert.EqualValues(t, 401, body(t, w)["code"])
			assert.NotEmpty(t, body(t, w)["message"])
		})
	}
	w := call{bearer: tokenFor(t, k, "u1")}.do(h)
	require.Equal(t, 200, w.Code)
	assert.Equal(t, map[string]any{"user": "u1", "has": true}, body(t, w))
}

func TestOptional_BadTokenIs401(t *testing.T) {
	v, k := mwSetup(t, nil)
	h := engine(v.Optional())

	w := call{}.do(h)
	require.Equal(t, 200, w.Code, "no token is a guest")
	assert.Equal(t, map[string]any{"user": "", "has": false}, body(t, w))

	assert.Equal(t, 401, call{bearer: "not-a-jwt"}.do(h).Code)
	assert.Equal(t, 401, call{cookies: map[string]string{accessCookie(): "x.y.z"}}.do(h).Code)
	assert.Equal(t, 401, call{header: map[string]string{"Authorization": "Basic dTpw"}}.do(h).Code)

	w = call{bearer: tokenFor(t, k, "u1")}.do(h)
	require.Equal(t, 200, w.Code)
	assert.Equal(t, map[string]any{"user": "u1", "has": true}, body(t, w))
}

func TestBearerWinsOverCookie(t *testing.T) {
	v, k := mwSetup(t, nil)
	for name, mw := range map[string]gin.HandlerFunc{"Required": v.Required(), "Optional": v.Optional()} {
		t.Run(name, func(t *testing.T) {
			h := engine(mw)
			cookie := map[string]string{accessCookie(): tokenFor(t, k, "from-cookie")}

			w := call{bearer: tokenFor(t, k, "from-bearer"), cookies: cookie}.do(h)
			require.Equal(t, 200, w.Code)
			assert.Equal(t, "from-bearer", body(t, w)["user"])

			// A bad bearer is not rescued by a good cookie.
			assert.Equal(t, 401, call{bearer: "not-a-jwt", cookies: cookie}.do(h).Code)
		})
	}
}

func TestCookie_Auth(t *testing.T) {
	v, k := mwSetup(t, nil)
	h := engine(v.Required())
	w := call{cookies: map[string]string{accessCookie(): tokenFor(t, k, "u1")}}.do(h)
	require.Equal(t, 200, w.Code)
	assert.Equal(t, "u1", body(t, w)["user"])
}

func TestCookie_CrossSitePost403(t *testing.T) {
	v, k := mwSetup(t, nil)
	h := engine(v.Required())
	ck := map[string]string{accessCookie(): tokenFor(t, k, "u1")}
	cases := map[string]map[string]string{
		"fetch metadata": {"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"},
		"same-site":      {"Sec-Fetch-Site": "same-site", "Origin": "https://evil.example.com"},
		"origin only":    {"Origin": "https://evil.example"},
	}
	for name, hd := range cases {
		t.Run(name, func(t *testing.T) {
			w := call{method: "POST", header: hd, cookies: ck}.do(h)
			assert.Equal(t, 403, w.Code)
			assert.EqualValues(t, 403, body(t, w)["code"])
		})
	}
	// Reading is not state-changing: a cross-site GET passes.
	assert.Equal(t, 200, call{header: map[string]string{"Sec-Fetch-Site": "cross-site"}, cookies: ck}.do(h).Code)
	// Optional checks a cookie request the same way; a guest with no cookie is not one.
	opt := engine(v.Optional())
	assert.Equal(t, 403, call{method: "POST", header: map[string]string{"Sec-Fetch-Site": "cross-site"}, cookies: ck}.do(opt).Code)
	assert.Equal(t, 200, call{method: "POST", header: map[string]string{"Sec-Fetch-Site": "cross-site"}}.do(opt).Code)
}

func TestCookie_SameOriginPostOK(t *testing.T) {
	v, k := mwSetup(t, nil)
	h := engine(v.Required())
	ck := map[string]string{accessCookie(): tokenFor(t, k, "u1")}
	assert.Equal(t, 200, call{method: "POST", header: map[string]string{"Sec-Fetch-Site": "same-origin"}, cookies: ck}.do(h).Code)
	assert.Equal(t, 200, call{method: "POST", header: map[string]string{"Origin": "http://example.com"}, cookies: ck}.do(h).Code)
	assert.Equal(t, 200, call{method: "POST", cookies: ck}.do(h).Code, "no browser headers: not a browser")
}

func TestCookie_TrustedOriginOK(t *testing.T) {
	v, k := mwSetup(t, map[string]any{"trusted_origins": []string{"https://app.example.org"}})
	h := engine(v.Required())
	ck := map[string]string{accessCookie(): tokenFor(t, k, "u1")}
	assert.Equal(t, 200, call{method: "POST", header: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://app.example.org"}, cookies: ck}.do(h).Code)
	assert.Equal(t, 403, call{method: "POST", header: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, cookies: ck}.do(h).Code)
}

func TestBearer_CrossSiteOK(t *testing.T) {
	v, k := mwSetup(t, nil)
	h := engine(v.Required())
	w := call{method: "POST", bearer: tokenFor(t, k, "u1"),
		header: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}}.do(h)
	assert.Equal(t, 200, w.Code, w.Body.String())
}

func TestRequired_BadTrustedOriginPanics(t *testing.T) {
	v, _ := mwSetup(t, map[string]any{"trusted_origins": []string{"app.example.org"}})
	assert.PanicsWithValue(t, "auth.trusted_origins: invalid origin \"app.example.org\"", func() { v.Required() })
}

func TestVerifyUnavailableIs503(t *testing.T) {
	old := jwksTimeout
	jwksTimeout = 200 * time.Millisecond
	t.Cleanup(func() { jwksTimeout = old })
	_, k := mwSetup(t, nil)
	tok := tokenFor(t, k, "u1")

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	v := remoteVerifier(t, deadURL)

	for name, mw := range map[string]gin.HandlerFunc{"Required": v.Required(), "Optional": v.Optional()} {
		t.Run(name, func(t *testing.T) {
			w := call{bearer: tok}.do(engine(mw))
			assert.Equal(t, 503, w.Code)
			assert.EqualValues(t, 503, body(t, w)["code"])
		})
	}
}

func TestCookieNames(t *testing.T) {
	a, r := cookieNames("")
	assert.True(t, strings.HasPrefix(a, "__Host-"), a)
	assert.True(t, strings.HasPrefix(r, "__Host-"), r)
	assert.NotEqual(t, a, r)

	a, r = cookieNames(".example.com")
	assert.False(t, strings.HasPrefix(a, "__Host-"), a)
	assert.False(t, strings.HasPrefix(r, "__Host-"), r)
	assert.NotEqual(t, a, r)
}

func TestCookie_NameFollowsCookieDomain(t *testing.T) {
	v, k := mwSetup(t, map[string]any{"cookie_domain": ".example.com"})
	h := engine(v.Required())
	a, _ := cookieNames(".example.com")
	assert.Equal(t, 200, call{cookies: map[string]string{a: tokenFor(t, k, "u1")}}.do(h).Code)
	// the host-only name is not read when a domain is configured
	assert.Equal(t, 401, call{cookies: map[string]string{accessCookie(): tokenFor(t, k, "u1")}}.do(h).Code)
}

func TestFrom_WithoutPrincipal(t *testing.T) {
	_, ok := From(httptest.NewRequest("GET", "/", nil).Context())
	assert.False(t, ok)
}

func TestRequireMFA(t *testing.T) {
	v, k := mwSetup(t, nil)
	mfa := func(p *Principal) { p.MFA = true }
	stale := func(p *Principal) { p.MFA, p.AuthTime = true, time.Now().Add(-2*time.Hour) }
	cases := []struct {
		name string
		tok  string
		code int
	}{
		{"fresh mfa", tokenFor(t, k, "u1", mfa), 200},
		{"no mfa", tokenFor(t, k, "u1"), 403},
		{"old mfa", tokenFor(t, k, "u1", stale), 403},
		{"no token", "", 401},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := call{bearer: c.tok}.do(engine(v.Optional(), RequireMFA(time.Hour)))
			assert.Equal(t, c.code, w.Code, w.Body.String())
			if c.code != 200 {
				assert.EqualValues(t, c.code, body(t, w)["code"])
			}
		})
	}
}

// A verifier knows no sessions and cannot renew: an expired token, also one whose
// key has since been removed, is a 401 on Optional as on Required, so that the
// client renews it. Without a token, Optional sees a guest.
func TestVerifier_ExpiredTokenIs401(t *testing.T) {
	removed := mustKeys(t, issuerConfig(t, "old", keySpec{"old", newECKey(t)})).
		mustSign(t, principal(), time.Now().Add(-time.Hour))
	v, k := mwSetup(t, nil)
	expired := k.mustSign(t, principal(), time.Now().Add(-time.Hour))
	_, refresh := cookieNames("")
	for name, mw := range map[string]gin.HandlerFunc{"Required": v.Required(), "Optional": v.Optional()} {
		h := engine(mw)
		for tname, tok := range map[string]string{"expired": expired, "removed key": removed} {
			w := call{cookies: map[string]string{accessCookie(): tok, refresh: "r"}}.do(h)
			assert.Equal(t, 401, w.Code, name+" cookie "+tname)
			assert.Empty(t, w.Result().Cookies(), "a verifier does not renew")
			assert.Equal(t, 401, call{bearer: tok}.do(h).Code, name+" bearer "+tname)
		}
	}
	assert.Equal(t, 200, call{}.do(engine(v.Optional())).Code)
	assert.Equal(t, 200, call{cookies: map[string]string{refresh: "r"}}.do(engine(v.Optional())).Code,
		"a verifier ignores the refresh cookie")
}
