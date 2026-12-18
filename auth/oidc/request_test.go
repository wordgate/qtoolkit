package oidc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthorize_PKCE(t *testing.T) {
	e := newEnv(t)
	for name, tc := range map[string]struct {
		client string
		change []string
		ok     bool
	}{
		"public":                          {"cli", nil, true},
		"public, no challenge":            {"cli", []string{"code_challenge", "", "code_challenge_method", ""}, false},
		"public, plain":                   {"cli", []string{"code_challenge_method", "plain"}, false},
		"public, no method":               {"cli", []string{"code_challenge_method", ""}, false},
		"public, not base64url":           {"cli", []string{"code_challenge", "+" + challenge()[1:]}, false},
		"public, short":                   {"cli", []string{"code_challenge", challenge()[1:]}, false},
		"confidential":                    {"web", nil, true},
		"confidential, no challenge":      {"web", []string{"code_challenge", "", "code_challenge_method", ""}, true},
		"confidential, plain":             {"web", []string{"code_challenge_method", "plain"}, false},
		"confidential, no method":         {"web", []string{"code_challenge_method", ""}, false},
		"confidential, method without it": {"web", []string{"code_challenge", ""}, false},
	} {
		t.Run(name, func(t *testing.T) {
			to := location(t, e.browser().do("GET", authorizeURL(tc.client, tc.change...), nil))
			if tc.ok {
				assert.Equal(t, "/signin", to.Path)
				return
			}
			assert.Equal(t, "/callback", to.Path)
			assert.Equal(t, "invalid_request", to.Query().Get("error"))
			assert.Equal(t, "st", to.Query().Get("state"))
		})
	}
}

func TestAuthorize_Refused(t *testing.T) {
	e := newEnv(t)
	for name, tc := range map[string]struct {
		change []string
		want   string
	}{
		"request object":     {[]string{"request", "x.y.z"}, "request_not_supported"},
		"request URI":        {[]string{"request_uri", "https://app.example.com/r"}, "request_uri_not_supported"},
		"implicit":           {[]string{"response_type", "id_token"}, "unsupported_response_type"},
		"hybrid":             {[]string{"response_type", "code id_token"}, "unsupported_response_type"},
		"no response type":   {[]string{"response_type", ""}, "invalid_request"},
		"fragment":           {[]string{"response_mode", "fragment"}, "invalid_request"},
		"form post":          {[]string{"response_mode", "form_post"}, "invalid_request"},
		"no openid":          {[]string{"scope", "email"}, "invalid_scope"},
		"no scope":           {[]string{"scope", ""}, "invalid_scope"},
		"none and login":     {[]string{"prompt", "none login"}, "invalid_request"},
		"silent, but public": {[]string{"prompt", "none"}, "login_required"},
		"bad hint":           {[]string{"id_token_hint", "x.y.z"}, "login_required"},
	} {
		t.Run(name, func(t *testing.T) {
			to := location(t, e.browser().do("GET", authorizeURL("cli", tc.change...), nil))
			assert.Equal(t, "127.0.0.1:5555", to.Host)
			assert.Equal(t, tc.want, to.Query().Get("error"))
			assert.Equal(t, "st", to.Query().Get("state"))
		})
	}
	var n int64
	require.NoError(t, e.db.Table("oidc_requests").Count(&n).Error)
	assert.Zero(t, n, "a refused request stores nothing")
}

func TestAuthorize_RedirectURI(t *testing.T) {
	e := newEnv(t)
	for uri, ok := range map[string]bool{
		"http://127.0.0.1:5555/callback":   true,
		"http://localhost:5555/callback":   false,
		"https://evil.example/callback":    false,
		"http://127.0.0.1:5555/callback#x": false,
		"":                                 false,
	} {
		w := e.browser().do("GET", authorizeURL("cli", "redirect_uri", uri), nil)
		if ok {
			assert.Equal(t, "/signin", location(t, w).Path)
			continue
		}
		assert.Equal(t, 400, w.Code, uri)
		assert.Empty(t, w.Header().Get("Location"), uri)
	}
	w := e.browser().do("GET", authorizeURL("nobody", "redirect_uri", webURI), nil)
	assert.Equal(t, 400, w.Code)
	assert.Empty(t, w.Header().Get("Location"))
}

// A form may start a request. It continues as a GET, because the browser does not
// send the cookie with another site's POST.
func TestAuthorize_Post(t *testing.T) {
	e := newEnv(t)
	u, err := url.Parse(authorizeURL("cli"))
	require.NoError(t, err)
	b := e.browser()
	w := b.do("POST", "/authorize", u.Query())
	require.Equal(t, 303, w.Code)
	to := location(t, w)
	assert.Equal(t, "/authorize", to.Path)
	assert.Equal(t, u.Query(), to.Query())
	assert.Empty(t, w.Result().Cookies())
	assert.Equal(t, "/signin", location(t, b.do("GET", to.String(), nil)).Path)
}

func TestAuthorize_Browser(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	w := b.do("GET", authorizeURL("cli"), nil)
	first := location(t, w).Query().Get("request")
	require.Len(t, w.Result().Cookies(), 1)
	c := w.Result().Cookies()[0]
	assert.Equal(t, "__Host-oidc-browser", c.Name)
	assert.True(t, c.Secure)
	assert.True(t, c.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.Equal(t, "/", c.Path)
	assert.Empty(t, c.Domain)
	assert.Zero(t, c.MaxAge)

	// Two programs at the same time in one browser.
	w = b.do("GET", authorizeURL("laptop"), nil)
	second := location(t, w).Query().Get("request")
	assert.Empty(t, w.Result().Cookies(), "the cookie stays")
	for _, id := range []string{first, second} {
		assert.Equal(t, 200, b.do("GET", "/signin?request="+id, nil).Code)
	}

	assert.Equal(t, 404, e.browser().do("GET", "/signin?request="+first, nil).Code, "without the cookie")
	other := e.browser()
	other.authorize("cli")
	assert.Equal(t, 404, other.do("GET", "/signin?request="+first, nil).Code, "another browser")
	assert.Equal(t, 404, b.do("GET", "/signin?request=unknown", nil).Code)
	assert.Equal(t, 404, b.do("GET", "/signin", nil).Code)

	var stored []requestRow
	require.NoError(t, e.db.Find(&stored).Error)
	for _, row := range stored {
		assert.NotContains(t, string(row.BrowserHash), c.Value)
	}
	e.clock.move(requestTTL + time.Second)
	assert.Equal(t, 410, b.do("GET", "/signin?request="+first, nil).Code)
}

func (b *browser) request(id string) (Request, int) {
	b.e.t.Helper()
	w := b.do("GET", "/signin?request="+id, nil)
	var body struct{ Data Request }
	if w.Code == 200 {
		require.NoError(b.e.t, json.Unmarshal(w.Body.Bytes(), &body))
	}
	return body.Data, w.Code
}

func TestRequest_Content(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	req, _ := b.request(b.authorize("laptop", "scope", "openid org:1 org: profile facts", "login_hint", "jane"))
	assert.Equal(t, Request{ClientID: "laptop", ClientName: "Shared laptop", LoginHint: "jane",
		Scopes: []string{"openid", "org:1", "facts"}, SignIn: true}, req)
}

func TestRequest_SignIn(t *testing.T) {
	e := newEnv(t)
	const guest = -1 * time.Hour
	for name, tc := range map[string]struct {
		client string
		change []string
		ago    time.Duration // age of the sign-in when the request is made
		after  bool          // sign in after the request instead
		signIn bool
	}{
		"guest":                    {client: "cli", ago: guest, signIn: true},
		"signed in":                {client: "cli", ago: time.Hour},
		"prompt=login":             {client: "cli", change: []string{"prompt", "login"}, ago: time.Second, signIn: true},
		"prompt=login, again":      {client: "cli", change: []string{"prompt", "login"}, after: true},
		"max_age=0":                {client: "cli", change: []string{"max_age", "0"}, ago: time.Second, signIn: true},
		"max_age=0, again":         {client: "cli", change: []string{"max_age", "0"}, after: true},
		"login beats max_age":      {client: "cli", change: []string{"max_age", "9999", "prompt", "login"}, ago: time.Second, signIn: true},
		"reauthenticate":           {client: "laptop", ago: time.Second, signIn: true},
		"reauthenticate, max_age":  {client: "laptop", change: []string{"max_age", "9999"}, ago: time.Second, signIn: true},
		"reauthenticate, again":    {client: "laptop", after: true},
		"max_age=60, 59 s":         {client: "cli", change: []string{"max_age", "60"}, ago: 59 * time.Second},
		"max_age=60, 61 s":         {client: "cli", change: []string{"max_age", "60"}, ago: 61 * time.Second, signIn: true},
		"largest max_age":          {client: "cli", change: []string{"max_age", "18446744073709551615"}, ago: time.Hour},
		"select_account signed in": {client: "cli", change: []string{"prompt", "select_account"}, ago: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			b := e.browser()
			if tc.ago != guest && !tc.after {
				b.login("u1", tc.ago)
			}
			id := b.authorize(tc.client, tc.change...)
			if tc.after {
				b.login("u1", 0)
			}
			req, code := b.request(id)
			require.Equal(t, 200, code)
			assert.Equal(t, tc.signIn, req.SignIn)
			assert.False(t, req.Silent)
		})
	}
}

func TestRequest_EndedSessionIsAGuest(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", 0)
	id := b.authorize("cli")
	require.NoError(t, e.db.Exec("UPDATE auth_sessions SET expires_at = ?", time.Now().UTC().Add(time.Hour)).Error)
	e.clock.move(requestTTL - time.Minute)
	req, _ := b.request(id)
	assert.False(t, req.SignIn)
	require.NoError(t, e.db.Exec("UPDATE auth_sessions SET expires_at = ?", time.Now().UTC().Add(time.Minute)).Error)
	req, _ = b.request(id)
	assert.True(t, req.SignIn, "the session is over by the provider's clock")
}

func TestRequest_Silent(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", time.Hour)
	req, _ := b.request(b.authorize("web", "prompt", "none"))
	assert.True(t, req.Silent)
	assert.False(t, req.SignIn)
}

// The library finds its parameters whatever their case, the front does not.
func TestAuthorize_ParameterNames(t *testing.T) {
	e := newEnv(t)
	target := func(name, value string) string { return authorizeURL("cli") + "&" + url.Values{name: {value}}.Encode() }
	stored := func() requestRow {
		var row requestRow
		require.NoError(t, e.db.Order("created_at DESC").Take(&row).Error)
		return row
	}
	for _, name := range []string{"Prompt", "PROMPT", "pr\u00f6mpt"} {
		w := e.browser().do("GET", target(name, "none"), nil)
		require.Equal(t, "/signin", location(t, w).Path, name)
		assert.False(t, stored().Params.Silent, name)
	}
	w := e.browser().do("GET", target("Redirect_uri", "https://evil.example/"), nil)
	require.Equal(t, "/signin", location(t, w).Path)
	assert.Equal(t, redirectOf("cli"), stored().Params.RedirectURI)
	w = e.browser().do("GET", target("Client_id", "web"), nil)
	require.Equal(t, "/signin", location(t, w).Path)
	assert.Equal(t, "cli", stored().ClientID)
	w = e.browser().do("GET", target("\u017fcope", "openid offline_access"), nil) // a long s, which folds to s
	require.Equal(t, "/signin", location(t, w).Path)
	assert.NotContains(t, stored().Params.Scopes, "offline_access")
	w = e.browser().do("GET", target("State", strings.Repeat("x", 600)), nil)
	require.Equal(t, "/signin", location(t, w).Path)
	assert.Equal(t, "st", stored().Params.State)
}

// The library splits lists at single spaces, and so must the front.
func TestAuthorize_ListSeparators(t *testing.T) {
	e := newEnv(t)
	for _, change := range [][]string{{"prompt", "none "}, {"prompt", " none"}, {"scope", "openid\temail"}} {
		w := e.browser().do("GET", authorizeURL("cli", change...), nil)
		to := location(t, w)
		assert.Equal(t, "127.0.0.1:5555", to.Host, "%q", change)
		assert.NotEmpty(t, to.Query().Get("error"), "%q", change)
	}
	assert.Zero(t, e.rows("oidc_requests"))
}

// At the token endpoint: another client's name in another spelling.
func TestToken_ParameterNames(t *testing.T) {
	e := newEnv(t)
	code := e.browser().login("u1", 0).code("cli")
	w := e.redeem("cli", code, "Client_id", "laptop", "Code", "x", "Redirect_uri", "https://evil.example/")
	tokensOf(t, w)
}

// A person who signed in longer than access_ttl ago comes back to the sign-in page by
// a link: the auth kit's Optional renews the access cookie, and they are not asked
// for their password again.
func TestRequest_ExpiredAccessCookieIsRenewed(t *testing.T) {
	e := newEnv(t, func(*env) { viper.Set("auth.access_ttl", "1s") })
	tokens, err := e.kit.Login(context.Background(), "u1")
	require.NoError(t, err)
	b := e.browser()
	b.cookies["__Host-auth_access"], b.cookies["__Host-auth_refresh"] = tokens.AccessToken, tokens.RefreshToken
	id := b.authorize("cli")
	time.Sleep(2100 * time.Millisecond)
	_, err = e.kit.Verify(context.Background(), tokens.AccessToken)
	require.Error(t, err, "the access token has expired")

	req, code := b.request(id)
	require.Equal(t, 200, code)
	assert.False(t, req.SignIn)
	assert.NotEqual(t, tokens.AccessToken, b.cookies["__Host-auth_access"], "the cookie was renewed")
}
