package oidc

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	zcrypto "github.com/zitadel/oidc/v3/pkg/crypto"
	"github.com/zitadel/oidc/v3/pkg/op"
)

func TestDiscovery_Golden(t *testing.T) {
	e := newEnv(t)
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, httptest.NewRequest("GET", testIssuer+"/.well-known/openid-configuration", nil))
	require.Equal(t, 200, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.JSONEq(t, `{
		"issuer": "https://accounts.example.com",
		"authorization_endpoint": "https://accounts.example.com/authorize",
		"token_endpoint": "https://accounts.example.com/oauth/token",
		"userinfo_endpoint": "https://accounts.example.com/userinfo",
		"jwks_uri": "https://accounts.example.com/keys",
		"revocation_endpoint": "https://accounts.example.com/revoke",
		"device_authorization_endpoint": "https://accounts.example.com/device_authorization",
		"scopes_supported": ["email", "facts", "offline_access", "openid"],
		"response_types_supported": ["code"],
		"response_modes_supported": ["query"],
		"grant_types_supported": ["authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:device_code"],
		"subject_types_supported": ["public"],
		"id_token_signing_alg_values_supported": ["RS256"],
		"token_endpoint_auth_methods_supported": ["none", "client_secret_basic", "client_secret_post"],
		"revocation_endpoint_auth_methods_supported": ["none", "client_secret_basic", "client_secret_post"],
		"code_challenge_methods_supported": ["S256"],
		"claims_supported": ["iss", "sub", "aud", "exp", "iat", "azp", "client_id", "at_hash", "c_hash", "nonce", "auth_time", "amr"],
		"claims_parameter_supported": false,
		"request_parameter_supported": false,
		"request_uri_parameter_supported": false
	}`, w.Body.String())
}

func TestDiscovery_WithoutDevice(t *testing.T) {
	e := newEnv(t, func(*env) {
		viper.Set("auth.oidc.clients", change(1, "device", false))
		viper.Set("auth.oidc.device_url", "")
	})
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, httptest.NewRequest("GET", testIssuer+"/.well-known/openid-configuration", nil))
	require.Equal(t, 200, w.Code)
	assert.NotContains(t, w.Body.String(), "device")

	w = httptest.NewRecorder()
	e.router.ServeHTTP(w, httptest.NewRequest("POST", testIssuer+"/device_authorization", nil))
	assert.Equal(t, 404, w.Code)
}

func TestKeys_OnlyPublicParts(t *testing.T) {
	e := newEnv(t, func(*env) { viper.Set("auth.oidc.keys", []map[string]any{key("a"), key("b")}) })
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, httptest.NewRequest("GET", testIssuer+"/keys", nil))
	require.Equal(t, 200, w.Code)
	for _, private := range []string{`"d"`, `"p"`, `"q"`, `"dp"`, `"dq"`, `"qi"`} {
		assert.NotContains(t, w.Body.String(), private)
	}
	assert.Contains(t, w.Body.String(), `"kid":"a"`)
	assert.Contains(t, w.Body.String(), `"kid":"b"`)
}

// A key rotation takes three deployments. While one runs, an instance with the
// old configuration and one with the new serve at the same time.
func TestKeys_ThreeDeployments(t *testing.T) {
	type deployment struct {
		signing string
		keys    []string
	}
	start := func(d deployment) *Provider {
		setConfig(t)
		viper.Set("auth.oidc.signing_key", d.signing)
		var keys []map[string]any
		for _, k := range d.keys {
			keys = append(keys, key(k))
		}
		viper.Set("auth.oidc.keys", keys)
		p, err := New(nil, nil, Users{})
		require.NoError(t, err)
		return p
	}
	verifies := func(by, signer *Provider) error {
		ctx := context.Background()
		k, err := storage{signer}.SigningKey(ctx)
		require.NoError(t, err)
		s, err := op.SignerFromKey(k)
		require.NoError(t, err)
		token, err := zcrypto.Sign(map[string]any{"iss": testIssuer, "exp": time.Now().Add(time.Minute).Unix()}, s)
		require.NoError(t, err)
		_, err = by.verify(ctx, token)
		return err
	}
	steps := []deployment{{"a", []string{"a"}}, {"a", []string{"a", "b"}}, {"b", []string{"a", "b"}}, {"b", []string{"b"}}}
	for i := range steps[1:] {
		before, after := start(steps[i]), start(steps[i+1])
		assert.NoError(t, verifies(before, after), "step %d: old instance, new token", i+1)
		// The last step waits until the tokens of the old key have expired.
		if i < 2 {
			assert.NoError(t, verifies(after, before), "step %d: new instance, old token", i+1)
		}
	}
	assert.Error(t, verifies(start(steps[0]), start(steps[2])), "skipping the first deployment must show")
}
