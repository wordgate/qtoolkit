package social

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	clientID     = "client-1"
	clientSecret = "secret-1"
	appBase      = "https://app.example.com"
)

type grant struct {
	challenge string
	nonce     string
	redirect  string
}

// fake is one provider on httptest: authorize bookkeeping, token endpoint
// that checks PKCE and single use, JWKS, GitHub-style API.
type fake struct {
	srv  *httptest.Server
	key  *ecdsa.PrivateKey
	hang chan struct{}

	mu     sync.Mutex
	grants map[string]grant

	claims                             func(nonce string) map[string]any // id_token claims; nil: no id_token
	nonce                              string                            // when set, replaces the nonce in the id_token
	user                               string                            // GitHub /user body
	emails                             string                            // GitHub /user/emails body
	hangToken                          bool
	tokenStatus, keysStatus, apiStatus int // when set, the endpoint answers with it and no body
}

func newFake(t *testing.T) *fake {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	f := &fake{key: k, grants: map[string]grant{}, hang: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", f.token)
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		if f.keysStatus != 0 {
			w.WriteHeader(f.keysStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &k.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"}}})
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		if f.apiStatus != 0 {
			w.WriteHeader(f.apiStatus)
			return
		}
		if r.Header.Get("Authorization") != "Bearer at-1" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(f.user))
	})
	mux.HandleFunc("/user/emails", func(w http.ResponseWriter, r *http.Request) {
		if f.apiStatus != 0 {
			w.WriteHeader(f.apiStatus)
			return
		}
		if r.Header.Get("Authorization") != "Bearer at-1" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(f.emails))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() { close(f.hang); f.srv.Close() })
	return f
}

// approve plays the provider's login page: it remembers what the authorize
// request asked for and returns the code the browser comes back with.
func (f *fake) approve(t *testing.T, loc *url.URL) string {
	t.Helper()
	q := loc.Query()
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	require.NotEmpty(t, q.Get("code_challenge"))
	require.Equal(t, clientID, q.Get("client_id"))
	code := rand.Text()
	f.mu.Lock()
	f.grants[code] = grant{q.Get("code_challenge"), q.Get("nonce"), q.Get("redirect_uri")}
	f.mu.Unlock()
	return code
}

func (f *fake) token(w http.ResponseWriter, r *http.Request) {
	if f.hangToken {
		select {
		case <-f.hang:
		case <-r.Context().Done():
		}
		return
	}
	if f.tokenStatus != 0 {
		w.WriteHeader(f.tokenStatus)
		return
	}
	_ = r.ParseForm()
	f.mu.Lock()
	g, ok := f.grants[r.Form.Get("code")]
	delete(f.grants, r.Form.Get("code")) // a code works once
	f.mu.Unlock()
	sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
	user, pass, _ := r.BasicAuth()
	secretOK := (user == clientID && pass == clientSecret) || r.Form.Get("client_secret") == clientSecret
	if !ok || !secretOK || r.Form.Get("redirect_uri") != g.redirect ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}
	out := map[string]any{"access_token": "at-1", "token_type": "Bearer"}
	if f.claims != nil {
		n := g.nonce
		if f.nonce != "" {
			n = f.nonce
		}
		sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256,
			Key: jose.JSONWebKey{Key: f.key, KeyID: "k1"}}, (&jose.SignerOptions{}).WithType("JWT"))
		if err != nil {
			panic(err)
		}
		raw, err := jwt.Signed(sig).Claims(f.claims(n)).Serialize()
		if err != nil {
			panic(err)
		}
		out["id_token"] = raw
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fake) idClaims(iss string, extra map[string]any) func(string) map[string]any {
	return func(nonce string) map[string]any {
		m := map[string]any{
			"iss": iss, "aud": clientID, "sub": "sub-1", "nonce": nonce,
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
}

func (f *fake) endpoints() endpoints {
	return endpoints{Auth: f.srv.URL + "/authorize", Token: f.srv.URL + "/token",
		Keys: f.srv.URL + "/keys", Issuer: f.srv.URL, API: f.srv.URL}
}

type result struct {
	id       Identity
	returnTo string
	called   int
}

func newRouter(t *testing.T, ps []*provider, res *result) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	require.NoError(t, mount(r, ps, appBase, 2*time.Second, func(c *gin.Context, id Identity, rt string) {
		res.id, res.returnTo = id, rt
		res.called++
		c.String(200, "ok")
	}))
	return r
}

func do(h http.Handler, method, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// begin starts a login and returns what the browser would hold afterwards.
func begin(t *testing.T, h http.Handler, name, returnTo string) (*url.URL, *http.Cookie) {
	t.Helper()
	target := "/auth/social/" + name
	if returnTo != "" {
		target += "?returnTo=" + url.QueryEscape(returnTo)
	}
	w := do(h, "GET", target)
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	var ck *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == "__Host-"+cookieName {
			ck = c
		}
	}
	require.NotNil(t, ck, "no flow cookie")
	assert.Equal(t, "/", ck.Path)
	assert.True(t, ck.HttpOnly)
	assert.True(t, ck.Secure, "app base is https")
	assert.Equal(t, http.SameSiteLaxMode, ck.SameSite)
	assert.Equal(t, 600, ck.MaxAge)
	return loc, ck
}

func callbackURL(name, code, state string) string {
	return "/auth/social/" + name + "/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
}

func googleFake(t *testing.T) (*fake, *provider) {
	f := newFake(t)
	f.claims = f.idClaims(f.srv.URL, map[string]any{"email": "a@x.com", "email_verified": true, "name": "Ann"})
	return f, newGoogle(clientID, clientSecret, f.endpoints())
}

func TestGoogle_HostedDomain(t *testing.T) {
	for name, tc := range map[string]struct {
		extra map[string]any
		want  string
	}{
		"workspace": {map[string]any{"hd": "school.org"}, "school.org"},
		"personal":  {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			claims := map[string]any{"email": "a@x.com", "email_verified": true, "name": "Ann"}
			for k, v := range tc.extra {
				claims[k] = v
			}
			f, g := googleFake(t)
			f.claims = f.idClaims(f.srv.URL, claims)
			var res result
			h := newRouter(t, []*provider{g}, &res)
			loc, ck := begin(t, h, "google", "/")
			w := do(h, "GET", callbackURL("google", f.approve(t, loc), loc.Query().Get("state")), ck)
			require.Equal(t, 200, w.Code, w.Body.String())
			assert.Equal(t, tc.want, res.id.HostedDomain)
		})
	}
}

func TestFlow_Success(t *testing.T) {
	f, g := googleFake(t)
	var res result
	h := newRouter(t, []*provider{g}, &res)

	loc, ck := begin(t, h, "google", "/a?b=1")
	assert.Equal(t, f.srv.URL+"/authorize", loc.Scheme+"://"+loc.Host+loc.Path)
	assert.Equal(t, appBase+"/auth/social/google/callback", loc.Query().Get("redirect_uri"))
	assert.NotEmpty(t, loc.Query().Get("state"))
	assert.NotEmpty(t, loc.Query().Get("nonce"))

	code := f.approve(t, loc)
	w := do(h, "GET", callbackURL("google", code, loc.Query().Get("state")), ck)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, Identity{Provider: "google", Subject: "sub-1", Email: "a@x.com", EmailVerified: true, Name: "Ann"}, res.id)
	assert.Equal(t, "/a?b=1", res.returnTo)
	var cleared bool
	for _, c := range w.Result().Cookies() {
		cleared = cleared || (c.Name == "__Host-"+cookieName && c.MaxAge < 0)
	}
	assert.True(t, cleared, "flow cookie must be cleared")
}

func TestCallback_Rejects(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder
	}{
		{"missing cookie", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			loc, _ := begin(t, h, "google", "")
			return do(h, "GET", callbackURL("google", f.approve(t, loc), loc.Query().Get("state")))
		}},
		{"wrong state", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			loc, ck := begin(t, h, "google", "")
			return do(h, "GET", callbackURL("google", f.approve(t, loc), "other"), ck)
		}},
		{"empty state", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			loc, ck := begin(t, h, "google", "")
			return do(h, "GET", callbackURL("google", f.approve(t, loc), ""), ck)
		}},
		{"state from another provider", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			loc, ck := begin(t, h, "google", "")
			return do(h, "GET", callbackURL("github", f.approve(t, loc), loc.Query().Get("state")), ck)
		}},
		{"wrong nonce", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			f.nonce = "not-the-nonce"
			loc, ck := begin(t, h, "google", "")
			return do(h, "GET", callbackURL("google", f.approve(t, loc), loc.Query().Get("state")), ck)
		}},
		{"missing PKCE verifier", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			loc, ck := begin(t, h, "google", "")
			fl, err := decodeFlow(ck.Value)
			require.NoError(t, err)
			fl.Verifier = ""
			ck.Value = fl.encode()
			return do(h, "GET", callbackURL("google", f.approve(t, loc), loc.Query().Get("state")), ck)
		}},
		{"replayed callback", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			loc, ck := begin(t, h, "google", "")
			u := callbackURL("google", f.approve(t, loc), loc.Query().Get("state"))
			require.Equal(t, 200, do(h, "GET", u, ck).Code)
			return do(h, "GET", u, ck)
		}},
		{"provider error", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			loc, ck := begin(t, h, "google", "")
			return do(h, "GET", "/auth/social/google/callback?error=access_denied&state="+url.QueryEscape(loc.Query().Get("state")), ck)
		}},
		{"garbage cookie", func(t *testing.T, f *fake, h http.Handler) *httptest.ResponseRecorder {
			loc, ck := begin(t, h, "google", "")
			ck.Value = "%%%"
			return do(h, "GET", callbackURL("google", f.approve(t, loc), loc.Query().Get("state")), ck)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, g := googleFake(t)
			gh := newGitHub(clientID, clientSecret, f.endpoints())
			var res result
			h := newRouter(t, []*provider{g, gh}, &res)
			w := tc.run(t, f, h)
			if tc.name == "replayed callback" {
				res.called-- // the first, legitimate call
			}
			assert.Equal(t, 401, w.Code, w.Body.String())
			assert.Zero(t, res.called, "onLogin must not run")
		})
	}
}

func TestReturnTo(t *testing.T) {
	cases := map[string]string{
		"/a?b=1":              "/a?b=1",
		"/":                   "/",
		"":                    "/",
		"//evil.com":          "/",
		"/\\evil.com":         "/",
		"https://evil.com":    "/",
		"javascript:alert(1)": "/",
		"/\t/evil.com":        "/",
		"/a\\b":               "/",
		"evil.com":            "/",
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			f, g := googleFake(t)
			var res result
			h := newRouter(t, []*provider{g}, &res)
			loc, ck := begin(t, h, "google", in)
			w := do(h, "GET", callbackURL("google", f.approve(t, loc), loc.Query().Get("state")), ck)
			require.Equal(t, 200, w.Code)
			assert.Equal(t, want, res.returnTo)
		})
	}
}

func TestReturnTo_TamperedCookieIsChecked(t *testing.T) {
	f, g := googleFake(t)
	var res result
	h := newRouter(t, []*provider{g}, &res)
	loc, ck := begin(t, h, "google", "/ok")
	fl, err := decodeFlow(ck.Value)
	require.NoError(t, err)
	fl.ReturnTo = "//evil.com"
	ck.Value = fl.encode()
	require.Equal(t, 200, do(h, "GET", callbackURL("google", f.approve(t, loc), loc.Query().Get("state")), ck).Code)
	assert.Equal(t, "/", res.returnTo)
}

func msFake(t *testing.T, tenant string, iss, tid string, extra map[string]any) (*fake, *provider) {
	f := newFake(t)
	ep := f.endpoints()
	ep.Issuer = f.srv.URL + "/%s/v2.0"
	m := map[string]any{"tid": tid, "oid": "o1"}
	for k, v := range extra {
		m[k] = v
	}
	f.claims = f.idClaims(f.srv.URL+"/"+iss+"/v2.0", m)
	return f, newMicrosoft(clientID, clientSecret, tenant, ep)
}

func loginWith(t *testing.T, name string, f *fake, p *provider) (*httptest.ResponseRecorder, *result) {
	var res result
	h := newRouter(t, []*provider{p}, &res)
	loc, ck := begin(t, h, name, "")
	return do(h, "GET", callbackURL(name, f.approve(t, loc), loc.Query().Get("state")), ck), &res
}

func TestMicrosoft_EmailNeverVerified(t *testing.T) {
	for _, claim := range []any{true, "true", nil} {
		f, p := msFake(t, "common", "T1", "T1", map[string]any{"email": "boss@victim.com", "email_verified": claim, "xms_edov": true, "name": "Eve"})
		w, res := loginWith(t, "microsoft", f, p)
		require.Equal(t, 200, w.Code, w.Body.String())
		assert.Equal(t, "boss@victim.com", res.id.Email)
		assert.False(t, res.id.EmailVerified, "claim %v", claim)
		assert.Equal(t, "microsoft", res.id.Provider)
		assert.Equal(t, "t1:o1", res.id.Subject)
	}
}

// Microsoft's sub differs per client id, so a new app registration or a second
// service would not know its users again. tid and oid are the same for all of them.
func TestMicrosoft_SubjectIsTheSameForEveryClient(t *testing.T) {
	for _, c := range []struct{ sub, tid, oid string }{{"sub-1", "T1", "O1"}, {"sub-2", "T1", "O1"}, {"sub-2", "t1", "o1"}} {
		f, p := msFake(t, "common", c.tid, c.tid, map[string]any{"sub": c.sub, "oid": c.oid})
		w, res := loginWith(t, "microsoft", f, p)
		require.Equal(t, 200, w.Code, w.Body.String())
		assert.Equal(t, "t1:o1", res.id.Subject)
	}
	f, p := msFake(t, "common", "T1", "T1", map[string]any{"oid": ""})
	w, res := loginWith(t, "microsoft", f, p)
	assert.Equal(t, 401, w.Code, "without oid there is no stable key")
	assert.Zero(t, res.called)
}

func TestMicrosoft_EmailFallsBackToPreferredUsername(t *testing.T) {
	f, p := msFake(t, "common", "T1", "T1", map[string]any{"preferred_username": "u@t1.com"})
	w, res := loginWith(t, "microsoft", f, p)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "u@t1.com", res.id.Email)
	assert.False(t, res.id.EmailVerified)
}

func TestMicrosoft_IssuerMatchesTid(t *testing.T) {
	cases := map[string]struct{ iss, tid string }{
		"issuer of another tenant": {"T2", "T1"},
		"no tid":                   {"T1", ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, p := msFake(t, "common", c.iss, c.tid, nil)
			if c.tid == "" {
				f.claims = f.idClaims(f.srv.URL+"/T1/v2.0", nil)
			}
			w, res := loginWith(t, "microsoft", f, p)
			assert.Equal(t, 401, w.Code, w.Body.String())
			assert.Zero(t, res.called)
		})
	}
	t.Run("matching", func(t *testing.T) {
		f, p := msFake(t, "common", "T1", "T1", nil)
		w, _ := loginWith(t, "microsoft", f, p)
		assert.Equal(t, 200, w.Code, w.Body.String())
	})
}

func TestMicrosoft_PinnedTenant(t *testing.T) {
	f, p := msFake(t, "T1", "T2", "T2", nil) // consistent token, but from a tenant we did not configure
	w, res := loginWith(t, "microsoft", f, p)
	assert.Equal(t, 401, w.Code, w.Body.String())
	assert.Zero(t, res.called)

	f, p = msFake(t, "T1", "T1", "T1", nil)
	w, _ = loginWith(t, "microsoft", f, p)
	assert.Equal(t, 200, w.Code, w.Body.String())
}

func ghFake(t *testing.T, emails string) (*fake, *provider) {
	f := newFake(t)
	f.user = `{"id": 4242, "login": "ann", "name": "Ann G"}`
	f.emails = emails
	return f, newGitHub(clientID, clientSecret, f.endpoints())
}

func TestGitHub_PrimaryVerifiedEmail(t *testing.T) {
	f, p := ghFake(t, `[
		{"email":"other@x.com","primary":false,"verified":true},
		{"email":"unverified@x.com","primary":true,"verified":false},
		{"email":"main@x.com","primary":true,"verified":true}]`)
	w, res := loginWith(t, "github", f, p)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, Identity{Provider: "github", Subject: "4242", Email: "main@x.com", EmailVerified: true, Name: "Ann G"}, res.id)
}

func TestGitHub_NoVerifiedEmail(t *testing.T) {
	f, p := ghFake(t, `[{"email":"u@x.com","primary":true,"verified":false},{"email":"v@x.com","primary":false,"verified":true}]`)
	w, res := loginWith(t, "github", f, p)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, Identity{Provider: "github", Subject: "4242", Name: "Ann G"}, res.id)
}

func TestProviderTimeout(t *testing.T) {
	assert.Less(t, providerTimeout, 10*time.Second)
	f, g := googleFake(t)
	f.hangToken = true
	var res result
	gin.SetMode(gin.TestMode)
	r := gin.New()
	require.NoError(t, mount(r, []*provider{g}, appBase, 300*time.Millisecond, func(c *gin.Context, id Identity, rt string) { res.called++ }))
	loc, ck := begin(t, r, "google", "")
	start := time.Now()
	w := do(r, "GET", callbackURL("google", f.approve(t, loc), loc.Query().Get("state")), ck)
	assert.Equal(t, 503, w.Code, w.Body.String())
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Zero(t, res.called)
}

func TestUnknownProvider404(t *testing.T) {
	_, g := googleFake(t)
	var res result
	h := newRouter(t, []*provider{g}, &res)
	assert.Equal(t, 404, do(h, "GET", "/auth/social/github").Code)
	assert.Equal(t, 404, do(h, "GET", "/auth/social/github/callback?code=x&state=y").Code)
}

func setConfig(t *testing.T, kv map[string]any) {
	t.Helper()
	viper.Reset()
	for k, v := range kv {
		viper.Set(k, v)
	}
	t.Cleanup(viper.Reset)
}

func TestMount_OnlyConfiguredProviders(t *testing.T) {
	setConfig(t, map[string]any{
		"auth.issuer":                         appBase,
		"auth.social.google.client_id":        "id",
		"auth.social.google.client_secret":    "s",
		"auth.social.microsoft.client_id":     "id",
		"auth.social.microsoft.client_secret": "s",
		"auth.social.microsoft.tenant":        "common",
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	require.NoError(t, Mount(r, func(*gin.Context, Identity, string) {}))
	w := do(r, "GET", "/auth/social/google")
	require.Equal(t, 302, w.Code)
	assert.True(t, strings.HasPrefix(w.Header().Get("Location"), "https://accounts.google.com/o/oauth2/v2/auth?"))
	w = do(r, "GET", "/auth/social/microsoft")
	require.Equal(t, 302, w.Code)
	assert.True(t, strings.HasPrefix(w.Header().Get("Location"), "https://login.microsoftonline.com/common/oauth2/v2.0/authorize?"))
	assert.Equal(t, 404, do(r, "GET", "/auth/social/github").Code)
}

func TestMount_ConfigErrors(t *testing.T) {
	cases := map[string]map[string]any{
		"auth.issuer":                      {"auth.social.google.client_id": "id", "auth.social.google.client_secret": "s"},
		"auth.social.google.client_secret": {"auth.issuer": appBase, "auth.social.google.client_id": "id"},
		"auth.social.github.client_id":     {"auth.issuer": appBase, "auth.social.github.client_secret": "s"},
		"auth.social.microsoft.tenant":     {"auth.issuer": appBase, "auth.social.microsoft.client_id": "id", "auth.social.microsoft.client_secret": "s", "auth.social.microsoft.tenant": "a/b"},
	}
	for want, cfg := range cases {
		t.Run(want, func(t *testing.T) {
			setConfig(t, cfg)
			err := Mount(gin.New(), func(*gin.Context, Identity, string) {})
			require.Error(t, err)
			assert.Contains(t, err.Error(), strings.SplitN(want, "#", 2)[0])
		})
	}
	for _, tenant := range []string{"common", "organizations", "consumers", "9188040d-6c67-4c5b-b112-36a304b66dad", "9188040D-6C67-4C5B-B112-36A304B66DAD"} {
		t.Run("tenant "+tenant, func(t *testing.T) {
			setConfig(t, map[string]any{"auth.issuer": appBase, "auth.social.microsoft.client_id": "id", "auth.social.microsoft.client_secret": "s", "auth.social.microsoft.tenant": tenant})
			assert.NoError(t, Mount(gin.New(), func(*gin.Context, Identity, string) {}))
		})
	}
	t.Run("nothing configured is fine", func(t *testing.T) {
		setConfig(t, nil)
		assert.NoError(t, Mount(gin.New(), func(*gin.Context, Identity, string) {}))
	})
}

func TestProviderFailure503(t *testing.T) {
	cases := map[string]func(f *fake) *provider{
		"token endpoint 500": func(f *fake) *provider {
			f.tokenStatus = 500
			return newGoogle(clientID, clientSecret, f.endpoints())
		},
		"token endpoint 503": func(f *fake) *provider {
			f.tokenStatus = 503
			return newGoogle(clientID, clientSecret, f.endpoints())
		},
		"jwks 500": func(f *fake) *provider {
			f.keysStatus = 500
			return newGoogle(clientID, clientSecret, f.endpoints())
		},
		"jwks unreachable": func(f *fake) *provider {
			ep := f.endpoints()
			ep.Keys = "http://127.0.0.1:1/keys"
			return newGoogle(clientID, clientSecret, ep)
		},
		"github user 502": func(f *fake) *provider {
			f.apiStatus = 502
			f.user = `{"id": 1}`
			return newGitHub(clientID, clientSecret, f.endpoints())
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := googleFake(t)
			p := mk(f)
			w, res := loginWith(t, p.name, f, p)
			assert.Equal(t, 503, w.Code, w.Body.String())
			assert.Zero(t, res.called)
		})
	}
	t.Run("a 4xx from the provider stays 401", func(t *testing.T) {
		f, _ := googleFake(t)
		f.tokenStatus = 400
		p := newGoogle(clientID, clientSecret, f.endpoints())
		w, _ := loginWith(t, "google", f, p)
		assert.Equal(t, 401, w.Code)
	})
}

func TestCookie_NameAndPath(t *testing.T) {
	_, g := googleFake(t)
	var res result
	gin.SetMode(gin.TestMode)

	// https: the __Host- prefix makes the browser refuse a cookie set by a sibling subdomain.
	r := gin.New()
	sub := r.Group("/api")
	require.NoError(t, mount(sub, []*provider{g}, appBase, 2*time.Second, func(c *gin.Context, id Identity, rt string) { res.called++ }))
	w := do(r, "GET", "/api/auth/social/google")
	require.Equal(t, 302, w.Code)
	ck := w.Result().Cookies()[0]
	assert.Equal(t, "__Host-auth_social", ck.Name)
	assert.Equal(t, "/", ck.Path)
	assert.True(t, ck.Secure)
	assert.Empty(t, ck.Domain)

	// http (local development): __Host- cannot be set, so a plain name and the mount path.
	r = gin.New()
	sub = r.Group("/api")
	require.NoError(t, mount(sub, []*provider{g}, "http://localhost:8080", 2*time.Second, func(c *gin.Context, id Identity, rt string) { res.called++ }))
	w = do(r, "GET", "/api/auth/social/google")
	require.Equal(t, 302, w.Code)
	ck = w.Result().Cookies()[0]
	assert.Equal(t, "auth_social", ck.Name)
	assert.Equal(t, "/api/auth/social", ck.Path)
	assert.False(t, ck.Secure)
}

func TestMicrosoft_AccountClass(t *testing.T) {
	cases := []struct {
		configured, tid string
		ok              bool
	}{
		{"organizations", "T1", true},
		{"organizations", msaTenant, false},
		{"consumers", msaTenant, true},
		{"consumers", "T1", false},
		{"common", msaTenant, true},
		{"common", "T1", true},
	}
	for _, c := range cases {
		t.Run(c.configured+"/"+c.tid, func(t *testing.T) {
			f, p := msFake(t, c.configured, c.tid, c.tid, nil)
			w, res := loginWith(t, "microsoft", f, p)
			if c.ok {
				assert.Equal(t, 200, w.Code, w.Body.String())
			} else {
				assert.Equal(t, 401, w.Code)
				assert.Zero(t, res.called)
			}
		})
	}
}
