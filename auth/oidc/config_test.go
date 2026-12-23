package oidc

import (
	"crypto/rsa"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// change returns the test clients with one value of one client replaced.
func change(i int, name string, value any) []map[string]any {
	c := testClients()
	c[i][name] = value
	return c
}

func TestNew_ConfigErrors(t *testing.T) {
	small := func() *rsa.PrivateKey {
		t.Setenv("GODEBUG", "rsa1024min=0")
		return rsaKey("small", 1024)
	}
	for name, tc := range map[string]struct {
		key   string
		value any
		want  string
	}{
		"issuer":                {"auth.issuer", "", "auth.issuer is required"},
		"login url":             {"auth.oidc.login_url", "", "auth.oidc.login_url is required"},
		"login url relative":    {"auth.oidc.login_url", "/signin", "auth.oidc.login_url must be an absolute URL without query and fragment"},
		"signing key":           {"auth.oidc.signing_key", "", "auth.oidc.signing_key is required"},
		"clients":               {"auth.oidc.clients", []map[string]any{}, "auth.oidc.clients is required"},
		"device url":            {"auth.oidc.device_url", "", "auth.oidc.device_url is required"},
		"unknown signing key":   {"auth.oidc.signing_key", "b", `auth.oidc.signing_key "b" is not the kid of any entry in auth.oidc.keys`},
		"key without kid":       {"auth.oidc.keys", []map[string]any{{"private_key": "x"}}, "auth.oidc.keys[0].kid is required"},
		"key twice":             {"auth.oidc.keys", []map[string]any{key("a"), key("a")}, `auth.oidc.keys[1].kid "a" is listed twice`},
		"not a key":             {"auth.oidc.keys", []map[string]any{{"kid": "a", "private_key": "secret text"}}, "auth.oidc.keys[0].private_key must be a PEM-encoded RSA private key of at least 2048 bits"},
		"small key":             {"auth.oidc.keys", []map[string]any{{"kid": "a", "private_key": pemOf(small())}}, "auth.oidc.keys[0].private_key must be a PEM-encoded RSA private key of at least 2048 bits"},
		"EC key":                {"auth.oidc.keys", []map[string]any{{"kid": "a", "private_key": pemOf(ecKey())}}, "auth.oidc.keys[0].private_key must be a PEM-encoded RSA private key of at least 2048 bits"},
		"http issuer":           {"auth.issuer", "http://accounts.example.com", "auth.issuer must be an https origin such as https://accounts.example.com"},
		"issuer with path":      {"auth.issuer", "https://accounts.example.com/id", "auth.issuer must be an https origin such as https://accounts.example.com"},
		"issuer with slash":     {"auth.issuer", "https://accounts.example.com/", "auth.issuer must be an https origin such as https://accounts.example.com"},
		"session ttl":           {"auth.session_ttl", "long", "auth.session_ttl must be a positive duration such as \"720h\""},
		"client id":             {"auth.oidc.clients", change(0, "id", ""), "auth.oidc.clients[0].id is required"},
		"client twice":          {"auth.oidc.clients", change(1, "id", "laptop"), `auth.oidc.clients[1].id "laptop" is listed twice`},
		"client name":           {"auth.oidc.clients", change(0, "name", ""), "auth.oidc.clients[0].name is required"},
		"client openid":         {"auth.oidc.clients", change(0, "scopes", []string{"email"}), "auth.oidc.clients[0].scopes must contain openid"},
		"audience is client":    {"auth.oidc.clients", change(1, "audience", "laptop"), `auth.oidc.clients[1].audience "laptop" is the id of a client`},
		"scope star":            {"auth.oidc.clients", change(0, "scopes", []string{"openid", "*"}), `auth.oidc.clients[0].scopes: "*" is not a scope; only a trailing * after a prefix is a pattern`},
		"scope inner star":      {"auth.oidc.clients", change(0, "scopes", []string{"openid", "a*b"}), `auth.oidc.clients[0].scopes: "a*b" is not a scope; only a trailing * after a prefix is a pattern`},
		"scope with blank":      {"auth.oidc.clients", change(0, "scopes", []string{"openid email"}), `auth.oidc.clients[0].scopes: "openid email" is not a scope; only a trailing * after a prefix is a pattern`},
		"secret":                {"auth.oidc.clients", change(2, "secret_sha256", "web-secret"), "auth.oidc.clients[2].secret_sha256 must be the SHA-256 of the secret as 64 hexadecimal digits"},
		"no way to sign in":     {"auth.oidc.clients", change(0, "redirect_uris", nil), "auth.oidc.clients[0] needs redirect_uris or device"},
		"device signs in again": {"auth.oidc.clients", change(1, "reauthenticate", true), "auth.oidc.clients[1]: reauthenticate does not work with device"},
		"idle ttl":              {"auth.oidc.clients", change(1, "idle_ttl", "long"), `auth.oidc.clients[1].idle_ttl must be a positive duration such as "8760h"`},
		"idle ttl zero":         {"auth.oidc.clients", change(1, "idle_ttl", "0s"), `auth.oidc.clients[1].idle_ttl must be a positive duration such as "8760h"`},
		"idle ttl for nothing":  {"auth.oidc.clients", change(0, "idle_ttl", "8760h"), "auth.oidc.clients[0].idle_ttl needs the scope offline_access"},
		"plain http redirect":   {"auth.oidc.clients", change(2, "redirect_uris", []string{"http://app.example.com/callback"}), `auth.oidc.clients[2].redirect_uris: "http://app.example.com/callback" must be https, or http on a loopback address, without fragment`},
		"redirect fragment":     {"auth.oidc.clients", change(2, "redirect_uris", []string{"https://app.example.com/#x"}), `auth.oidc.clients[2].redirect_uris: "https://app.example.com/#x" must be https, or http on a loopback address, without fragment`},
	} {
		t.Run(name, func(t *testing.T) {
			setConfig(t)
			viper.Set(tc.key, tc.value)
			_, err := New(nil, nil, Users{})
			require.Error(t, err)
			assert.Equal(t, tc.want, err.Error())
			assert.False(t, strings.Contains(err.Error(), "secret text"))
		})
	}
}

func TestNew_LoopbackIssuer(t *testing.T) {
	for _, issuer := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080", "http://accounts.localhost:8080"} {
		setConfig(t)
		viper.Set("auth.issuer", issuer)
		_, err := New(nil, nil, Users{})
		assert.NoError(t, err, issuer)
	}
}

func TestNew_RedirectUnderLocalhost(t *testing.T) {
	setConfig(t)
	viper.Set("auth.oidc.clients", change(2, "redirect_uris", []string{"http://console.localhost:8300/oidc/callback"}))
	_, err := New(nil, nil, Users{})
	assert.NoError(t, err)
	for _, host := range []string{"localhost.example.com", "evil-localhost", "localhost.evil.example"} {
		viper.Set("auth.oidc.clients", change(2, "redirect_uris", []string{"http://" + host + "/cb"}))
		_, err := New(nil, nil, Users{})
		assert.Error(t, err, host)
	}
}

func TestScopes_Match(t *testing.T) {
	setConfig(t)
	c, err := loadConfig()
	require.NoError(t, err)
	laptop := c.clients["laptop"]
	for requested, want := range map[string]string{
		"openid org:1":            "openid org:1",
		"openid org:":             "openid",
		"openid organisation":     "openid",
		"openid org:*":            "openid org:*", // a name like any other: it selects nothing more
		"openid offline_access":   "openid",
		"openid profile facts":    "openid facts",
		"openid openid email":     "openid email",
		"phone address something": "",
	} {
		assert.Equal(t, want, strings.Join(laptop.grant(strings.Fields(requested)), " "), requested)
	}
	assert.Equal(t, []string{"openid"}, c.clients["cli"].grant([]string{"openid", "facts"}))
	// Not a scope (RFC 6749, 3.3), and a reader may take it for two.
	for _, s := range []string{"org:1\tadmin", "org:1\nadmin", "org:1 admin", "org:1\u00a0admin", "org:\"1", "org:\\1"} {
		assert.Empty(t, laptop.grant([]string{s}), "%q", s)
	}
}

func TestRedirects_Match(t *testing.T) {
	setConfig(t)
	c, err := loadConfig()
	require.NoError(t, err)
	for uri, want := range map[string]bool{
		"http://127.0.0.1/callback":              true,
		"http://127.0.0.1:5555/callback":         true,
		"http://localhost:5555/callback":         false, // may resolve to another program (RFC 8252, 8.3)
		"http://[::1]:5555/callback":             false,
		"http://127.0.0.2:5555/callback":         false,
		"https://127.0.0.1:5555/callback":        false,
		"http://127.0.0.1:5555/callback/":        false,
		"http://127.0.0.1:5555/callback?a=b":     false,
		"http://127.0.0.1:5555/callback#a":       false,
		"http://user@127.0.0.1:5555/callback":    false,
		"http://127.0.0.1:5555/%63allback":       false,
		"http://127.0.0.1:x/callback":            false,
		"http://127.0.0.1.evil.example/callback": false,
		"http://a.localhost.evil.example/cb":     false,
		"":                                       false,
	} {
		assert.Equal(t, want, c.clients["cli"].redirects(uri), uri)
	}
	assert.True(t, c.clients["web"].redirects(webURI))
	assert.False(t, c.clients["web"].redirects("https://app.example.com:444/callback"))
}
