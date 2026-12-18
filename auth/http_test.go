package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/api"
)

// httpKit is newKit plus routes: POST /login (SetCookies), the kit's own, GET /me
// behind the kit's Required, GET and POST /guest behind its Optional, and GET /token behind
// the verifier's Required, which reads no session.
func httpKit(t *testing.T, extra map[string]any) (*Kit, *memStore, *testClock, *gin.Engine) {
	t.Helper()
	cfg := issuerConfig(t, "k1", keySpec{"k1", newECKey(t)})
	cfg["session_ttl"] = "1h"
	for k, v := range extra {
		cfg[k] = v
	}
	setConfig(t, cfg)
	store := newMemStore()
	k, err := New(store)
	require.NoError(t, err)
	clock := &testClock{t: time.Now()}
	k.now = clock.now

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/login", func(c *gin.Context) {
		tokens, err := k.Login(c.Request.Context(), "u1")
		if err != nil {
			c.Status(500)
			return
		}
		if err := k.SetCookies(c, tokens); err != nil {
			api.Fail(c, err)
			return
		}
		c.Status(204)
	})
	k.Mount(r)
	r.GET("/me", k.Required(), func(c *gin.Context) { c.String(200, "ok") })
	guest := func(c *gin.Context) {
		p, _ := From(c.Request.Context())
		c.String(200, "ok "+p.UserID)
	}
	r.GET("/guest", k.Optional(), guest)
	r.POST("/guest", k.Optional(), guest)
	r.GET("/token", k.Verifier.Required(), func(c *gin.Context) { c.String(200, "ok") })
	return k, store, clock, r
}

type req struct {
	method, path, body string
	cookies            map[string]string
	header             map[string]string
}

func (q req) do(h http.Handler) *httptest.ResponseRecorder {
	if q.method == "" {
		q.method = "POST"
	}
	r := httptest.NewRequest(q.method, "http://example.com"+q.path, strings.NewReader(q.body))
	if q.body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range q.header {
		r.Header.Set(k, v)
	}
	for k, v := range q.cookies {
		r.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func setCookies(w *httptest.ResponseRecorder) map[string]*http.Cookie {
	m := map[string]*http.Cookie{}
	for _, c := range w.Result().Cookies() {
		m[c.Name] = c
	}
	return m
}

func cookiesOf(t Tokens) map[string]string {
	a, r := cookieNames("")
	return map[string]string{a: t.AccessToken, r: t.RefreshToken}
}

func assertCleared(t *testing.T, w *httptest.ResponseRecorder, domain string) {
	t.Helper()
	a, r := cookieNames(domain)
	got := setCookies(w)
	require.Len(t, got, 2, "both cookies are cleared")
	for _, name := range []string{a, r} {
		c := got[name]
		require.NotNil(t, c, name)
		assert.Empty(t, c.Value)
		assert.Less(t, c.MaxAge, 0, name)
		assert.Equal(t, "/", c.Path, name)
		assert.True(t, c.Secure, name)
		assert.True(t, c.HttpOnly, name)
		assert.Equal(t, strings.TrimPrefix(domain, "."), c.Domain, name)
	}
}

func TestCookies_Attributes(t *testing.T) {
	for name, domain := range map[string]string{"host-only": "", "with domain": ".example.com"} {
		t.Run(name, func(t *testing.T) {
			extra := map[string]any{}
			if domain != "" {
				extra["cookie_domain"] = domain
			}
			_, _, _, h := httpKit(t, extra)
			w := req{path: "/login"}.do(h)
			require.Equal(t, 204, w.Code)
			a, r := cookieNames(domain)
			assert.Equal(t, domain == "", strings.HasPrefix(a, "__Host-"))
			got := setCookies(w)
			require.Len(t, got, 2)
			for cname, maxAge := range map[string]int{a: 3600, r: 3600} { // both live as long as the session
				c := got[cname]
				require.NotNil(t, c, cname)
				assert.NotEmpty(t, c.Value)
				assert.Equal(t, maxAge, c.MaxAge, cname)
				assert.Equal(t, "/", c.Path, "__Host- needs Path=/")
				assert.True(t, c.Secure)
				assert.True(t, c.HttpOnly)
				assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
				assert.Equal(t, strings.TrimPrefix(domain, "."), c.Domain, "no Domain at all for __Host-")
			}
			// the Set-Cookie line itself: a Domain attribute would make the browser drop __Host-
			if domain == "" {
				for _, line := range w.Result().Header.Values("Set-Cookie") {
					assert.NotContains(t, line, "Domain")
				}
			}
		})
	}
}

func TestRefresh_CookieInCookieOut(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	first, _ := login(t, k)
	w := req{path: "/auth/refresh", cookies: cookiesOf(first)}.do(h)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))

	a, r := cookieNames("")
	got := setCookies(w)
	require.NotNil(t, got[a])
	require.NotNil(t, got[r])
	assert.NotEqual(t, first.RefreshToken, got[r].Value)
	assert.NotContains(t, w.Body.String(), got[a].Value, "tokens are not in the body")
	assert.NotContains(t, w.Body.String(), got[r].Value, "tokens are not in the body")
	assert.NotContains(t, w.Body.String(), "Token")

	// the new cookies work
	assert.Equal(t, 200, req{method: "GET", path: "/me", cookies: map[string]string{a: got[a].Value}}.do(h).Code)
	assert.Equal(t, 200, req{path: "/auth/refresh", cookies: map[string]string{r: got[r].Value}}.do(h).Code)
}

func TestRefresh_BodyInBodyOut(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	first, _ := login(t, k)
	// a cross-site header changes nothing: this is not a cookie request
	w := req{path: "/auth/refresh", body: `{"refreshToken":"` + first.RefreshToken + `"}`,
		header: map[string]string{"Sec-Fetch-Site": "cross-site"}}.do(h)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assert.Empty(t, w.Result().Cookies(), "no cookies for an app")
	data := body(t, w)["data"].(map[string]any)
	assert.NotEmpty(t, data["accessToken"])
	assert.NotEmpty(t, data["refreshToken"])
	assert.NotEqual(t, first.RefreshToken, data["refreshToken"])
	assert.EqualValues(t, 600, data["expiresIn"])
	_, err := k.Verify(context.Background(), data["accessToken"].(string))
	assert.NoError(t, err)
}

func TestRefresh_CookieCrossSite403(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	first, _ := login(t, k)
	w := req{path: "/auth/refresh", cookies: cookiesOf(first), header: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}}.do(h)
	assert.Equal(t, 403, w.Code)
	assert.Empty(t, w.Result().Cookies(), "a forged request must not log the user out")
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assert.Equal(t, 200, req{path: "/auth/refresh", cookies: cookiesOf(first)}.do(h).Code, "the token was not used up")
}

func TestRefresh_TrustedOriginOK(t *testing.T) {
	k, _, _, h := httpKit(t, map[string]any{"trusted_origins": []string{"https://app.example.org"}})
	first, _ := login(t, k)
	w := req{path: "/auth/refresh", cookies: cookiesOf(first), header: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://app.example.org"}}.do(h)
	assert.Equal(t, 200, w.Code)
}

func TestRefresh_401ClearsCookies(t *testing.T) {
	k, _, clock, h := httpKit(t, nil)
	first, _ := login(t, k)
	a, r := cookieNames("")

	cases := map[string]req{
		"unknown token": {path: "/auth/refresh", cookies: map[string]string{a: "x", r: "unknown"}},
		"no token":      {path: "/auth/refresh"},
		"garbage body":  {path: "/auth/refresh", body: `{"refreshToken":"unknown"}`},
	}
	for name, q := range cases {
		t.Run(name, func(t *testing.T) {
			w := q.do(h)
			assert.Equal(t, 401, w.Code, w.Body.String())
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			assertCleared(t, w, "")
		})
	}

	t.Run("expired session", func(t *testing.T) {
		clock.add(2 * time.Hour)
		w := req{path: "/auth/refresh", cookies: cookiesOf(first)}.do(h)
		assert.Equal(t, 401, w.Code)
		assertCleared(t, w, "")
	})
}

func TestRefresh_401ClearsCookies_WithDomain(t *testing.T) {
	_, _, _, h := httpKit(t, map[string]any{"cookie_domain": ".example.com"})
	_, r := cookieNames(".example.com")
	w := req{path: "/auth/refresh", cookies: map[string]string{r: "unknown"}}.do(h)
	assert.Equal(t, 401, w.Code)
	assertCleared(t, w, ".example.com")
}

func TestRefresh_5xxKeepsCookies(t *testing.T) {
	k, store, _, h := httpKit(t, nil)
	first, _ := login(t, k)
	store.commitErr = errors.New("database is down: secret detail")
	w := req{path: "/auth/refresh", cookies: cookiesOf(first)}.do(h)
	assert.Equal(t, 503, w.Code, w.Body.String())
	assert.Empty(t, w.Result().Cookies(), "a database hiccup must not log the user out")
	assert.NotContains(t, w.Body.String(), "secret detail")
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))

	store.commitErr = nil
	assert.Equal(t, 200, req{path: "/auth/refresh", cookies: cookiesOf(first)}.do(h).Code, "the same cookie works once the database is back")
}

func TestLogout_RevokesAndClears(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	first, p := login(t, k)
	a, _ := cookieNames("")
	require.Equal(t, 200, req{method: "GET", path: "/me", cookies: map[string]string{a: first.AccessToken}}.do(h).Code)

	w := req{path: "/auth/logout", cookies: cookiesOf(first)}.do(h)
	assert.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assertCleared(t, w, "")
	assert.True(t, revoked(t, k, p.SessionID))

	assert.Equal(t, 401, req{method: "GET", path: "/me", cookies: map[string]string{a: first.AccessToken}}.do(h).Code)
	refuses(t, k, first.RefreshToken)
}

func TestLogout_OnlyRefreshTokenLeft(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	first, p := login(t, k)
	_, r := cookieNames("")
	w := req{path: "/auth/logout", cookies: map[string]string{r: first.RefreshToken}}.do(h) // the access cookie has expired
	assert.Equal(t, 200, w.Code)
	assertCleared(t, w, "")
	assert.True(t, revoked(t, k, p.SessionID))
}

func TestLogout_AppWithBodyOrBearer(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	first, p := login(t, k)
	w := req{path: "/auth/logout", body: `{"refreshToken":"` + first.RefreshToken + `"}`}.do(h)
	assert.Equal(t, 200, w.Code)
	assert.True(t, revoked(t, k, p.SessionID))

	second, p2 := login(t, k)
	w = req{path: "/auth/logout", header: map[string]string{"Authorization": "Bearer " + second.AccessToken}}.do(h)
	assert.Equal(t, 200, w.Code)
	assert.True(t, revoked(t, k, p2.SessionID), "an access token alone ends its session")
}

// Somebody who signs out and closes the page at once, or loses the connection, is
// signed out all the same.
func TestEndings_ClientHangsUp(t *testing.T) {
	access, refresh := cookieNames("")
	gone, hangUp := context.WithCancel(context.Background())
	hangUp()
	logout := func(name string, value func(Tokens) string) func(*testing.T, *Kit, http.Handler, Tokens, Principal) {
		return func(t *testing.T, _ *Kit, h http.Handler, tokens Tokens, _ Principal) {
			r := httptest.NewRequestWithContext(gone, "POST", "http://example.com/auth/logout", nil)
			r.AddCookie(&http.Cookie{Name: name, Value: value(tokens)})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			assert.Equal(t, 200, w.Code, w.Body.String())
		}
	}
	for name, end := range map[string]func(*testing.T, *Kit, http.Handler, Tokens, Principal){
		"logout with the refresh token": logout(refresh, func(t Tokens) string { return t.RefreshToken }),
		"logout with the access token":  logout(access, func(t Tokens) string { return t.AccessToken }),
		"Revoke": func(t *testing.T, k *Kit, _ http.Handler, _ Tokens, p Principal) {
			assert.NoError(t, k.Revoke(gone, p.SessionID))
		},
		"RevokeUser": func(t *testing.T, k *Kit, _ http.Handler, _ Tokens, p Principal) {
			assert.NoError(t, k.RevokeUser(gone, p.UserID))
		},
	} {
		t.Run(name, func(t *testing.T) {
			k, store, _, h := httpKit(t, nil)
			tokens, p := login(t, k)
			k.store = ctxStore{store}
			end(t, k, h, tokens, p)
			assert.True(t, revoked(t, k, p.SessionID))
		})
	}
}

func TestLogout_NoSessionStillSucceeds(t *testing.T) {
	_, _, _, h := httpKit(t, nil)
	_, r := cookieNames("")
	for name, q := range map[string]req{
		"nothing":       {path: "/auth/logout"},
		"unknown token": {path: "/auth/logout", cookies: map[string]string{r: "unknown"}},
		"bad bearer":    {path: "/auth/logout", header: map[string]string{"Authorization": "Bearer nonsense"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := q.do(h)
			assert.Equal(t, 200, w.Code, w.Body.String())
			assertCleared(t, w, "")
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		})
	}
}

func TestLogout_CookieCrossSite403(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	first, p := login(t, k)
	w := req{path: "/auth/logout", cookies: cookiesOf(first), header: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}}.do(h)
	assert.Equal(t, 403, w.Code)
	assert.Empty(t, w.Result().Cookies())
	assert.False(t, revoked(t, k, p.SessionID))
}

func TestLogout_StoreFailsIsNotASuccess(t *testing.T) {
	k, store, _, h := httpKit(t, nil)
	first, p := login(t, k)
	store.commitErr = errors.New("boom")
	w := req{path: "/auth/logout", cookies: cookiesOf(first)}.do(h)
	assert.Equal(t, 503, w.Code)
	assert.Empty(t, w.Result().Cookies(), "the user must be able to try again")
	store.commitErr = nil
	assert.False(t, revoked(t, k, p.SessionID))
}

// failingStore reads sessions with an error.
type failingStore struct {
	SessionStore
	err error
}

func (s failingStore) Session(context.Context, string) (*Session, error) { return nil, s.err }

// A password reset or a sign-out from everywhere must also end the access tokens that
// are out: the kit's Required and Optional read the session on every request.
func TestKit_AccessTokenOfAnEndedSessionIs401(t *testing.T) {
	ctx := context.Background()
	for name, end := range map[string]func(t *testing.T, k *Kit, store *memStore, clock *testClock, p Principal){
		"Revoke": func(t *testing.T, k *Kit, _ *memStore, _ *testClock, p Principal) {
			require.NoError(t, k.Revoke(ctx, p.SessionID))
		},
		"RevokeUser": func(t *testing.T, k *Kit, _ *memStore, _ *testClock, p Principal) {
			require.NoError(t, k.RevokeUser(ctx, p.UserID))
		},
		"expired": func(_ *testing.T, _ *Kit, _ *memStore, clock *testClock, _ Principal) { clock.add(2 * time.Hour) },
		"row is gone": func(_ *testing.T, _ *Kit, store *memStore, _ *testClock, _ Principal) {
			store.sessions = map[string]Session{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			k, store, clock, h := httpKit(t, nil)
			tokens, p := login(t, k)
			get := func(path string) *httptest.ResponseRecorder {
				return req{method: "GET", path: path, header: map[string]string{"Authorization": "Bearer " + tokens.AccessToken}}.do(h)
			}
			for _, path := range []string{"/me", "/guest", "/token"} {
				require.Equal(t, 200, get(path).Code, path)
			}
			end(t, k, store, clock, p)
			assert.Equal(t, 401, get("/me").Code, "Required")
			assert.Equal(t, 401, get("/guest").Code, "Optional: an ended session is a bad token, not a guest")
			assert.Equal(t, 200, get("/token").Code, "the verifier knows no sessions: it accepts the token until it expires")
		})
	}
}

// When the sessions cannot be read nobody gets in, and nobody is told to sign in again.
func TestKit_SessionStoreDownIs503(t *testing.T) {
	k, store, _, h := httpKit(t, nil)
	tokens, _ := login(t, k)
	k.store = failingStore{store, errors.New("boom: secret detail")}
	for _, path := range []string{"/me", "/guest"} {
		w := req{method: "GET", path: path, header: map[string]string{"Authorization": "Bearer " + tokens.AccessToken}}.do(h)
		assert.Equal(t, 503, w.Code, path)
		assert.NotContains(t, w.Body.String(), "ok", "the handler must not run")
		assert.NotContains(t, w.Body.String(), "secret detail")
	}
	w := req{method: "GET", path: "/guest"}.do(h)
	assert.Equal(t, 200, w.Code, "a guest has no session to read")
	assert.Equal(t, 401, req{method: "GET", path: "/me"}.do(h).Code)
}

func TestMount_JWKS(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	w := req{method: "GET", path: "/.well-known/jwks.json"}.do(h)
	require.Equal(t, 200, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "json")
	m := body(t, w)
	keys := m["keys"].([]any)
	require.Len(t, keys, 1)
	key := keys[0].(map[string]any)
	assert.Equal(t, "k1", key["kid"])
	assert.Equal(t, "ES256", key["alg"])
	assert.NotContains(t, key, "d", "no private key")
	assert.Equal(t, 1, len(k.keys.jwks().Keys))
}

func TestMount_OnlyItsRoutes(t *testing.T) {
	k, _, _, _ := httpKit(t, nil)
	r := gin.New()
	k.Mount(r)
	var got []string
	for _, ro := range r.Routes() {
		got = append(got, ro.Method+" "+ro.Path)
	}
	assert.ElementsMatch(t, []string{"POST /auth/refresh", "POST /auth/logout", "GET /.well-known/jwks.json"}, got)
}

// A page on another site can submit a form to us. SameSite=Lax keeps our cookies
// off that request, but the response of a top-level navigation may still set
// cookies: answering 200 and clearing them would sign the user out.
func TestCrossSiteWithoutCookies_Is403AndSetsNothing(t *testing.T) {
	_, _, _, h := httpKit(t, nil)
	cross := map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}
	for _, path := range []string{"/auth/logout", "/auth/refresh"} {
		t.Run(path, func(t *testing.T) {
			w := req{path: path, header: cross}.do(h)
			assert.Equal(t, 403, w.Code, w.Body.String())
			assert.Empty(t, w.Result().Cookies(), "a forged request must not touch the user's cookies")
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))

			// the same request as a form would send it: no JSON, no Authorization header
			w = req{path: path, body: "x=1", header: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example", "Content-Type": "application/x-www-form-urlencoded"}}.do(h)
			assert.Equal(t, 403, w.Code)
			assert.Empty(t, w.Result().Cookies())
		})
	}
	// no browser headers (curl, a server): nothing to protect, same answers as before
	assert.Equal(t, 200, req{path: "/auth/logout"}.do(h).Code)
	assert.Equal(t, 401, req{path: "/auth/refresh"}.do(h).Code)
}

// An app is not a form: a refresh token in a JSON body, or an Authorization header,
// cannot be sent by another site, so cross-site headers do not matter.
func TestCrossSite_AppRequestsAreNotChecked(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	cross := map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}
	first, p := login(t, k)
	bearer := map[string]string{"Authorization": "Bearer " + first.AccessToken, "Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}
	assert.Equal(t, 200, req{path: "/auth/logout", header: bearer}.do(h).Code)
	assert.True(t, revoked(t, k, p.SessionID))

	second, p2 := login(t, k)
	assert.Equal(t, 200, req{path: "/auth/logout", body: `{"refreshToken":"` + second.RefreshToken + `"}`, header: cross}.do(h).Code)
	assert.True(t, revoked(t, k, p2.SessionID))
}

// The refresh token decides how the answer goes out, not any other cookie.
func TestRefresh_BodyTokenWinsOverCookies(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	app, _ := login(t, k)
	browser, _ := login(t, k)
	w := req{path: "/auth/refresh", body: `{"refreshToken":"` + app.RefreshToken + `"}`, cookies: cookiesOf(browser)}.do(h)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Empty(t, w.Result().Cookies(), "the answer goes where the refresh token came from")
	data := body(t, w)["data"].(map[string]any)
	assert.NotEmpty(t, data["accessToken"])
	assert.NotEmpty(t, data["refreshToken"])
	assert.NotEqual(t, app.RefreshToken, data["refreshToken"])

	// and only the access cookie next to a body token
	app2, _ := login(t, k)
	a, _ := cookieNames("")
	w = req{path: "/auth/refresh", body: `{"refreshToken":"` + app2.RefreshToken + `"}`, cookies: map[string]string{a: browser.AccessToken}}.do(h)
	require.Equal(t, 200, w.Code)
	assert.Empty(t, w.Result().Cookies())
	assert.NotEmpty(t, body(t, w)["data"].(map[string]any)["refreshToken"])
}

// A browser sends "Authorization: Basic" by itself when a form on another site
// posts to https://user:pass@host/..., so any Authorization header cannot mean
// "an app": only a well-formed bearer token does.
func TestCrossSite_BasicAuthorizationIsNotAnApp(t *testing.T) {
	k, _, _, h := httpKit(t, nil)
	first, p := login(t, k)
	for name, authz := range map[string]string{"basic": "Basic dTpw", "empty bearer": "Bearer ", "two words": "Bearer a b", "bare scheme": "Bearer"} {
		for cname, cookies := range map[string]map[string]string{"no cookies": nil, "refresh cookie": cookiesOf(first)} {
			t.Run(name+"/"+cname, func(t *testing.T) {
				for _, path := range []string{"/auth/logout", "/auth/refresh"} {
					w := req{path: path, cookies: cookies, header: map[string]string{"Authorization": authz, "Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}}.do(h)
					assert.Equal(t, 403, w.Code, path)
					assert.Empty(t, w.Result().Cookies(), path)
				}
			})
		}
	}
	assert.False(t, revoked(t, k, p.SessionID))
}

// expiredLogin signs in 11 minutes ago: the access token has expired by the real
// clock, which the verifier reads, while the session (1h) is live.
func expiredLogin(t *testing.T, k *Kit, clock *testClock) Tokens {
	t.Helper()
	clock.add(-11 * time.Minute)
	tokens, err := k.Login(context.Background(), "u1")
	require.NoError(t, err)
	clock.add(11 * time.Minute)
	_, err = k.Verify(context.Background(), tokens.AccessToken)
	require.Error(t, err, "the access token has expired")
	return tokens
}

// A browser keeps the access cookie as long as the session. When its token has
// expired, or the cookie is missing, the kit's Optional and Required renew both
// cookies with the refresh cookie and let the person in: a page reached by a link
// has no script that could call /auth/refresh.
func TestKit_RenewsCookiesInPlace(t *testing.T) {
	a, r := cookieNames("")
	for name, cookies := range map[string]func(Tokens) map[string]string{
		"expired access token": cookiesOf,
		"no access cookie":     func(t Tokens) map[string]string { return map[string]string{r: t.RefreshToken} },
	} {
		for _, path := range []string{"/guest", "/me"} {
			t.Run(name+" "+path, func(t *testing.T) {
				k, _, clock, h := httpKit(t, nil)
				tokens := expiredLogin(t, k, clock)
				w := req{method: "GET", path: path, cookies: cookies(tokens)}.do(h)
				require.Equal(t, 200, w.Code, w.Body.String())
				if path == "/guest" {
					assert.Equal(t, "ok u1", w.Body.String(), "a signed-in person is not a guest")
				}
				assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), "the response carries tokens")
				got := setCookies(w)
				require.NotNil(t, got[a])
				require.NotNil(t, got[r])
				assert.Equal(t, 3600, got[a].MaxAge)
				assert.NotEqual(t, tokens.RefreshToken, got[r].Value, "the refresh token is rotated")

				// The other requests of the same page carry the same old cookies.
				assert.Equal(t, 200, req{method: "GET", path: path, cookies: cookies(tokens)}.do(h).Code)

				// The new cookies work, and are not renewed again.
				w = req{method: "GET", path: path, cookies: map[string]string{a: got[a].Value, r: got[r].Value}}.do(h)
				assert.Equal(t, 200, w.Code)
				assert.Empty(t, setCookies(w))
			})
		}
	}
}

// When the session has ended the cookies are cleared: Optional sees a guest,
// Required answers 401, and the browser stops sending them.
func TestKit_DeadSessionClearsCookies(t *testing.T) {
	for name, tokensOf := range map[string]func(*Kit, *testClock) Tokens{
		"expired access token": func(k *Kit, clock *testClock) Tokens { return expiredLogin(t, k, clock) },
		"valid access token":   func(k *Kit, _ *testClock) Tokens { tokens, _ := login(t, k); return tokens },
	} {
		t.Run(name, func(t *testing.T) {
			k, _, clock, h := httpKit(t, nil)
			tokens := tokensOf(k, clock)
			require.NoError(t, k.RevokeUser(context.Background(), "u1"))

			w := req{method: "GET", path: "/guest", cookies: cookiesOf(tokens)}.do(h)
			require.Equal(t, 200, w.Code, w.Body.String())
			assert.Equal(t, "ok ", w.Body.String())
			assertCleared(t, w, "")

			w = req{method: "GET", path: "/me", cookies: cookiesOf(tokens)}.do(h)
			assert.Equal(t, 401, w.Code)
			assertCleared(t, w, "")
		})
	}
}

// If the store fails the renewal the answer is 503 and the cookies stay: the
// session may be fine.
func TestKit_RenewStoreDownIs503(t *testing.T) {
	k, store, clock, h := httpKit(t, nil)
	tokens := expiredLogin(t, k, clock)
	store.commitErr = errors.New("database is down: secret detail")
	for _, path := range []string{"/guest", "/me"} {
		w := req{method: "GET", path: path, cookies: cookiesOf(tokens)}.do(h)
		assert.Equal(t, 503, w.Code, path)
		assert.Empty(t, setCookies(w), path)
		assert.NotContains(t, w.Body.String(), "ok", "the handler must not run")
		assert.NotContains(t, w.Body.String(), "secret detail")
	}
	store.commitErr = nil
	assert.Equal(t, 200, req{method: "GET", path: "/me", cookies: cookiesOf(tokens)}.do(h).Code)
}

// A form on another site is refused before the refresh token is used, also when
// only the refresh cookie is left.
func TestKit_RenewRefusesCrossSite(t *testing.T) {
	k, store, clock, h := httpKit(t, nil)
	tokens := expiredLogin(t, k, clock)
	_, r := cookieNames("")
	for name, cookies := range map[string]map[string]string{
		"both cookies":   cookiesOf(tokens),
		"refresh cookie": {r: tokens.RefreshToken},
	} {
		w := req{path: "/guest", cookies: cookies, header: map[string]string{"Sec-Fetch-Site": "cross-site"}}.do(h)
		assert.Equal(t, 403, w.Code, name)
		assert.Empty(t, setCookies(w), name)
	}
	assert.Zero(t, store.marked, "the refresh token was not used")
}

// An app sends a bearer token: an expired one is a 401, whatever cookies there are.
// The app refreshes its tokens itself.
func TestKit_ExpiredBearerIs401(t *testing.T) {
	k, store, clock, h := httpKit(t, nil)
	tokens := expiredLogin(t, k, clock)
	for _, path := range []string{"/guest", "/me"} {
		w := req{method: "GET", path: path, cookies: cookiesOf(tokens),
			header: map[string]string{"Authorization": "Bearer " + tokens.AccessToken}}.do(h)
		assert.Equal(t, 401, w.Code, path)
		assert.Empty(t, setCookies(w), path)
	}
	assert.Zero(t, store.marked)
}

// After a key rotation an access cookie signed by the removed key is renewed too.
func TestKit_RenewsTokenOfRemovedKey(t *testing.T) {
	removed := mustKeys(t, issuerConfig(t, "old", keySpec{"old", newECKey(t)})).
		mustSign(t, Principal{UserID: "u1", SessionID: "s1", AuthTime: time.Now()}, time.Now().Add(-time.Hour))
	k, _, _, h := httpKit(t, nil)
	tokens, _ := login(t, k)
	a, r := cookieNames("")
	w := req{method: "GET", path: "/guest", cookies: map[string]string{a: removed, r: tokens.RefreshToken}}.do(h)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "ok u1", w.Body.String())
	assert.NotNil(t, setCookies(w)[a])
}
