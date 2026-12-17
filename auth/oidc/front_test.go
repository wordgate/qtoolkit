package oidc

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func form(pairs ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		v.Add(pairs[i], pairs[i+1])
	}
	return v
}

func basic(id, secret string) []string {
	return []string{"Authorization", "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(id)+":"+url.QueryEscape(secret)))}
}

func TestFront_Rules(t *testing.T) {
	e := newEnv(t)
	refresh := form("grant_type", "refresh_token", "client_id", "cli", "refresh_token", "x")
	for name, tc := range map[string]struct {
		method, target string
		form           url.Values
		header         []string
		status         int
		err            string
	}{
		"token by GET":           {"GET", "/oauth/token", nil, nil, 405, "invalid_request"},
		"revoke by GET":          {"GET", "/revoke", nil, nil, 405, "invalid_request"},
		"device by GET":          {"GET", "/device_authorization", nil, nil, 405, "invalid_request"},
		"callback by POST":       {"POST", "/authorize/callback", form("id", "x"), nil, 405, "invalid_request"},
		"discovery by POST":      {"POST", "/.well-known/openid-configuration", nil, nil, 405, "invalid_request"},
		"userinfo by PUT":        {"PUT", "/userinfo", nil, nil, 405, "invalid_request"},
		"parameter twice":        {"GET", authorizeURL("cli") + "&client_id=cli", nil, nil, 400, "invalid_request"},
		"parameter twice, body":  {"POST", "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {"cli", "cli"}}, nil, 400, "invalid_request"},
		"long query":             {"GET", "/authorize?x=" + strings.Repeat("a", 16383), nil, nil, 400, "invalid_request"},
		"long body":              {"POST", "/oauth/token", form("x", strings.Repeat("a", 65535)), nil, 413, "invalid_request"},
		"refresh token in URL":   {"POST", "/oauth/token?refresh_token=x", form("grant_type", "refresh_token", "client_id", "cli"), nil, 400, "invalid_request"},
		"access token in URL":    {"GET", "/userinfo?access_token=x", nil, nil, 400, "invalid_request"},
		"long state":             {"GET", authorizeURL("cli", "state", strings.Repeat("s", 513)), nil, nil, 400, "invalid_request"},
		"long nonce":             {"GET", authorizeURL("cli", "nonce", strings.Repeat("s", 513)), nil, nil, 400, "invalid_request"},
		"long login hint":        {"GET", authorizeURL("cli", "login_hint", strings.Repeat("s", 257)), nil, nil, 400, "invalid_request"},
		"long scope":             {"GET", authorizeURL("cli", "scope", strings.Repeat("s", 1025)), nil, nil, 400, "invalid_request"},
		"long challenge":         {"GET", authorizeURL("cli", "code_challenge", strings.Repeat("s", 129)), nil, nil, 400, "invalid_request"},
		"bad max_age":            {"GET", authorizeURL("cli", "max_age", "-1"), nil, nil, 400, "invalid_request"},
		"no grant type":          {"POST", "/oauth/token", form("client_id", "cli"), nil, 400, "invalid_request"},
		"client credentials":     {"POST", "/oauth/token", form("grant_type", "client_credentials", "client_id", "cli"), nil, 400, "unsupported_grant_type"},
		"JWT bearer":             {"POST", "/oauth/token", form("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer", "client_id", "cli", "assertion", "x"), nil, 400, "unsupported_grant_type"},
		"token exchange":         {"POST", "/oauth/token", form("grant_type", "urn:ietf:params:oauth:grant-type:token-exchange", "client_id", "cli"), nil, 400, "unsupported_grant_type"},
		"grant not registered":   {"POST", "/oauth/token", form("grant_type", "refresh_token", "client_id", "laptop", "refresh_token", "x"), nil, 400, "unauthorized_client"},
		"device not registered":  {"POST", "/oauth/token", form("grant_type", "urn:ietf:params:oauth:grant-type:device_code", "client_id", "laptop", "device_code", "x"), nil, 400, "unauthorized_client"},
		"unknown client":         {"POST", "/oauth/token", form("grant_type", "refresh_token", "client_id", "nobody", "refresh_token", "x"), nil, 401, "invalid_client"},
		"unknown client, code":   {"POST", "/oauth/token", form("grant_type", "authorization_code", "client_id", "nobody", "code", "x"), nil, 401, "invalid_client"},
		"no client":              {"POST", "/oauth/token", form("grant_type", "refresh_token", "refresh_token", "x"), nil, 401, "invalid_client"},
		"wrong secret":           {"POST", "/oauth/token", form("grant_type", "refresh_token", "refresh_token", "x"), basic("web", "wrong"), 401, "invalid_client"},
		"no secret":              {"POST", "/oauth/token", form("grant_type", "refresh_token", "client_id", "web", "refresh_token", "x"), nil, 401, "invalid_client"},
		"secret of a public one": {"POST", "/oauth/token", form("grant_type", "refresh_token", "client_id", "cli", "client_secret", "x", "refresh_token", "x"), nil, 401, "invalid_client"},
		"two clients":            {"POST", "/oauth/token", form("grant_type", "refresh_token", "client_id", "cli", "refresh_token", "x"), basic("web", webSecret), 401, "invalid_client"},
		"two methods":            {"POST", "/oauth/token", form("grant_type", "refresh_token", "client_secret", webSecret, "refresh_token", "x"), basic("web", webSecret), 401, "invalid_client"},
		"client assertion":       {"POST", "/oauth/token", form("grant_type", "refresh_token", "client_id", "cli", "client_assertion", "x", "refresh_token", "x"), nil, 401, "invalid_client"},
		"revoke, wrong secret":   {"POST", "/revoke", form("token", "x"), basic("web", "wrong"), 401, "invalid_client"},
		"basic":                  {"POST", "/oauth/token", form("grant_type", "refresh_token", "refresh_token", "x"), basic("web", webSecret), 400, "invalid_grant"},
		"secret in the body":     {"POST", "/oauth/token", form("grant_type", "refresh_token", "client_id", "web", "client_secret", webSecret, "refresh_token", "x"), nil, 400, "invalid_grant"},
		"public by basic":        {"POST", "/oauth/token", form("grant_type", "refresh_token", "refresh_token", "x"), basic("cli", ""), 400, "invalid_grant"},
		"public":                 {"POST", "/oauth/token", refresh, nil, 400, "invalid_grant"},
		"introspection":          {"POST", "/oauth/introspect", nil, nil, 404, ""},
		"end session":            {"GET", "/end_session", nil, nil, 404, ""},
		"health":                 {"GET", "/healthz", nil, nil, 404, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := e.browser().do(tc.method, tc.target, tc.form, tc.header...)
			assert.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.err, errorOf(w))
			assert.Empty(t, w.Header().Get("Location"))
			if tc.status == 405 {
				assert.NotEmpty(t, w.Header().Get("Allow"))
			}
			if tc.status == 401 {
				assert.Equal(t, `Basic realm="oauth"`, w.Header().Get("WWW-Authenticate"))
			}
		})
	}
}

func TestFront_OwnFailure(t *testing.T) {
	e := newEnv(t)
	pool, err := e.db.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())

	w := e.post("/oauth/token", form("grant_type", "refresh_token", "client_id", "cli", "refresh_token", "x"))
	assert.Equal(t, 503, w.Code)
	assert.JSONEq(t, `{"error":"temporarily_unavailable"}`, w.Body.String())
	assert.Equal(t, "5", w.Header().Get("Retry-After"))

	w = e.browser().do("GET", authorizeURL("cli"), nil)
	to := location(t, w)
	assert.Equal(t, "127.0.0.1:5555", to.Host)
	assert.Equal(t, url.Values{"error": {"server_error"}, "state": {"st"}}, to.Query())

	w = e.browser().do("GET", "/authorize/callback?id=x", nil)
	assert.Equal(t, 503, w.Code)
	assert.JSONEq(t, `{"error":"temporarily_unavailable"}`, w.Body.String())
}

func TestFront_Headers(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		method, target string
		form           url.Values
		cached         bool
	}{
		{"GET", "/.well-known/openid-configuration", nil, true},
		{"GET", "/keys", nil, true},
		{"GET", authorizeURL("cli"), nil, false},
		{"GET", "/authorize/callback?id=x", nil, false},
		{"POST", "/oauth/token", form("grant_type", "refresh_token", "client_id", "cli", "refresh_token", "x"), false},
		{"GET", "/userinfo", nil, false},
		{"POST", "/revoke", form("client_id", "cli", "token", "x"), false},
		{"POST", "/device_authorization", form("client_id", "cli", "scope", "openid"), false},
		{"OPTIONS", "/oauth/token", nil, false},
	} {
		w := e.browser().do(tc.method, tc.target, tc.form, "Origin", "https://evil.example", "Access-Control-Request-Method", "POST")
		for name := range w.Header() {
			assert.False(t, strings.HasPrefix(name, "Access-Control-"), "%s: %s", tc.target, name)
		}
		if tc.cached {
			assert.NotEqual(t, "no-store", w.Header().Get("Cache-Control"), tc.target)
		} else {
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), tc.target)
		}
	}
}
