package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/api"
)

func pemKey(t *testing.T, k any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func newECKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return k
}

type keySpec struct {
	kid string
	key *ecdsa.PrivateKey
}

// setConfig replaces all auth.* settings.
func setConfig(t *testing.T, kv map[string]any) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	for k, v := range kv {
		viper.Set("auth."+k, v)
	}
}

func issuerConfig(t *testing.T, signing string, ks ...keySpec) map[string]any {
	var list []map[string]any
	for _, k := range ks {
		list = append(list, map[string]any{"kid": k.kid, "private_key": pemKey(t, k.key)})
	}
	return map[string]any{
		"issuer": "https://accounts.example.com", "audience": "example",
		"signing_key": signing, "keys": list,
	}
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func base64Dec(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func (k *keys) mustSign(t *testing.T, p Principal, now time.Time) string {
	t.Helper()
	raw, err := k.sign(p, now)
	require.NoError(t, err)
	return raw
}

func principal() Principal {
	return Principal{UserID: "u1", SessionID: "s1", MFA: true, AuthTime: time.Unix(1_700_000_000, 0).UTC()}
}

func mustKeys(t *testing.T, cfg map[string]any) *keys {
	t.Helper()
	setConfig(t, cfg)
	c, err := loadConfig()
	require.NoError(t, err)
	k, err := newKeys(c)
	require.NoError(t, err)
	return k
}

func TestVerify_RoundTrip(t *testing.T) {
	a := keySpec{"2026-12", newECKey(t)}
	k := mustKeys(t, issuerConfig(t, "2026-12", a))
	raw, err := k.sign(principal(), time.Now())
	require.NoError(t, err)

	v, err := NewVerifier()
	require.NoError(t, err)
	got, err := v.Verify(context.Background(), raw)
	require.NoError(t, err)
	assert.Equal(t, principal(), got)
}

func TestVerify_Rejects(t *testing.T) {
	a := keySpec{"a", newECKey(t)}
	base := issuerConfig(t, "a", a)
	k := mustKeys(t, base)
	now := time.Now()
	good, err := k.sign(principal(), now)
	require.NoError(t, err)

	other, err := k.sign(Principal{UserID: "u2", SessionID: "s2"}, now)
	require.NoError(t, err)

	forge := func(mut func(map[string]any)) string {
		c := map[string]any{}
		for kk, vv := range base {
			c[kk] = vv
		}
		mut(c)
		return mustKeys(t, c).mustSign(t, principal(), now)
	}
	expired, err := k.sign(principal(), now.Add(-time.Hour))
	require.NoError(t, err)
	noSubject, err := k.sign(Principal{SessionID: "s1"}, now)
	require.NoError(t, err)
	wrongIss := forge(func(c map[string]any) { c["issuer"] = "https://evil.example.com" })
	wrongAud := forge(func(c map[string]any) { c["audience"] = "other" })

	parts := strings.Split(good, ".")
	otherParts := strings.Split(other, ".")
	tampered := parts[0] + "." + otherParts[1] + "." + parts[2]

	none := b64(`{"alg":"none","typ":"JWT"}`) + "." + parts[1] + "."

	// HS256 with the public key as the secret.
	pub := a.key.PublicKey
	secret, err := x509.MarshalPKIXPublicKey(&pub)
	require.NoError(t, err)
	hs, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: secret}, nil)
	require.NoError(t, err)
	payload, err := base64Dec(parts[1])
	require.NoError(t, err)
	jws, err := hs.Sign(payload)
	require.NoError(t, err)
	hsTok, err := jws.CompactSerialize()
	require.NoError(t, err)

	// A key that is not in the list.
	stranger := mustKeys(t, issuerConfig(t, "a", keySpec{"a", newECKey(t)})).mustSign(t, principal(), now)

	setConfig(t, base)
	v, err := NewVerifier()
	require.NoError(t, err)
	for name, raw := range map[string]string{
		"expired": expired, "wrong issuer": wrongIss, "wrong audience": wrongAud,
		"alg none": none, "HS256 with public key": hsTok, "tampered payload": tampered,
		"empty subject": noSubject, "unknown key": stranger, "garbage": "x.y.z", "empty": "",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), raw)
			require.Error(t, err)
			if raw != "" {
				assert.NotContains(t, err.Error(), raw)
			}
		})
	}
	_, err = v.Verify(context.Background(), good)
	require.NoError(t, err)
}

func TestVerify_OldKeyStillListed(t *testing.T) {
	a, b := keySpec{"a", newECKey(t)}, keySpec{"b", newECKey(t)}
	oldTok := mustKeys(t, issuerConfig(t, "a", a, b)).mustSign(t, principal(), time.Now())
	// Step 2 of a rotation: signing key switched, old key still listed.
	newTok := mustKeys(t, issuerConfig(t, "b", a, b)).mustSign(t, principal(), time.Now())
	v, err := NewVerifier()
	require.NoError(t, err)
	for _, raw := range []string{oldTok, newTok} {
		_, err = v.Verify(context.Background(), raw)
		require.NoError(t, err)
	}
}

func TestVerify_RemovedKeyRejected(t *testing.T) {
	a, b := keySpec{"a", newECKey(t)}, keySpec{"b", newECKey(t)}
	oldTok := mustKeys(t, issuerConfig(t, "a", a, b)).mustSign(t, principal(), time.Now())
	setConfig(t, issuerConfig(t, "b", b))
	v, err := NewVerifier()
	require.NoError(t, err)
	_, err = v.Verify(context.Background(), oldTok)
	require.Error(t, err)
}

func TestRemote_PicksUpNewKey(t *testing.T) {
	a, b := keySpec{"a", newECKey(t)}, keySpec{"b", newECKey(t)}
	var mu sync.Mutex
	served := []keySpec{a}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var set jose.JSONWebKeySet
		for _, k := range served {
			set.Keys = append(set.Keys, jose.JSONWebKey{Key: &k.key.PublicKey, KeyID: k.kid, Algorithm: "ES256", Use: "sig"})
		}
		_ = json.NewEncoder(w).Encode(set)
	}))
	defer srv.Close()

	tokA := mustKeys(t, issuerConfig(t, "a", a, b)).mustSign(t, principal(), time.Now())
	tokB := mustKeys(t, issuerConfig(t, "b", a, b)).mustSign(t, principal(), time.Now())

	setConfig(t, map[string]any{"issuer": "https://accounts.example.com", "audience": "example", "jwks_url": srv.URL})
	v, err := NewVerifier()
	require.NoError(t, err)
	_, err = v.Verify(context.Background(), tokA)
	require.NoError(t, err)
	_, err = v.Verify(context.Background(), tokB)
	require.Error(t, err)

	mu.Lock()
	served = append(served, b)
	mu.Unlock()
	// go-oidc reports a fetch as done before it clears it, so this may still get the old keys.
	require.Eventually(t, func() bool {
		_, err := v.Verify(context.Background(), tokB)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
}

func TestJWKS_ListsPublicKeysOnly(t *testing.T) {
	a, b := keySpec{"a", newECKey(t)}, keySpec{"b", newECKey(t)}
	k := mustKeys(t, issuerConfig(t, "a", a, b))
	raw, err := json.Marshal(k.jwks())
	require.NoError(t, err)
	var set jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal(raw, &set))
	require.Len(t, set.Keys, 2)
	for _, key := range set.Keys {
		assert.True(t, key.IsPublic())
		assert.Equal(t, "ES256", key.Algorithm)
	}
	assert.NotContains(t, string(raw), `"d"`)
}

func TestConfig_Errors(t *testing.T) {
	a := keySpec{"a", newECKey(t)}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	p256 := func() map[string]any { return issuerConfig(t, "a", a) }

	cases := map[string]struct {
		mut  func(map[string]any)
		want string
	}{
		"missing issuer":   {func(c map[string]any) { delete(c, "issuer") }, "auth.issuer"},
		"missing audience": {func(c map[string]any) { delete(c, "audience") }, "auth.audience"},
		"unknown signing":  {func(c map[string]any) { c["signing_key"] = "zzz" }, "auth.signing_key"},
		"no signing key":   {func(c map[string]any) { delete(c, "signing_key") }, "auth.signing_key"},
		"rsa key":          {func(c map[string]any) { c["keys"] = []map[string]any{{"kid": "a", "private_key": pemKey(t, rsaKey)}} }, "auth.keys[0].private_key"},
		"not pem":          {func(c map[string]any) { c["keys"] = []map[string]any{{"kid": "a", "private_key": "nope"}} }, "auth.keys[0].private_key"},
		"duplicate kid": {func(c map[string]any) {
			c["keys"] = append(c["keys"].([]map[string]any), c["keys"].([]map[string]any)[0])
		}, "auth.keys[1].kid"},
		"empty kid":       {func(c map[string]any) { c["keys"] = []map[string]any{{"private_key": pemKey(t, a.key)}} }, "auth.keys[0].kid"},
		"both modes":      {func(c map[string]any) { c["jwks_url"] = "https://x.example.com/jwks" }, "auth.jwks_url"},
		"bad access_ttl":  {func(c map[string]any) { c["access_ttl"] = "-1m" }, "auth.access_ttl"},
		"bad session_ttl": {func(c map[string]any) { c["session_ttl"] = "0s" }, "auth.session_ttl"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := p256()
			tc.mut(cfg)
			setConfig(t, cfg)
			c, err := loadConfig()
			if err == nil {
				_, err = newKeys(c)
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "PRIVATE KEY")
		})
	}

	t.Run("neither mode for a verifier", func(t *testing.T) {
		setConfig(t, map[string]any{"issuer": "https://x", "audience": "x"})
		_, err := NewVerifier()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "auth.keys")
	})
}

func TestConfig_Defaults(t *testing.T) {
	setConfig(t, issuerConfig(t, "a", keySpec{"a", newECKey(t)}))
	c, err := loadConfig()
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, c.AccessTTL)
	assert.Equal(t, 720*time.Hour, c.SessionTTL)
}

func TestSign_ClaimsAndHeader(t *testing.T) {
	a := keySpec{"2026-12", newECKey(t)}
	k := mustKeys(t, issuerConfig(t, "2026-12", a))
	now := time.Unix(1_800_000_000, 0)
	raw, err := k.sign(principal(), now)
	require.NoError(t, err)
	parts := strings.Split(raw, ".")
	hdr, _ := base64Dec(parts[0])
	body, _ := base64Dec(parts[1])
	var h map[string]any
	var c map[string]any
	require.NoError(t, json.Unmarshal(hdr, &h))
	require.NoError(t, json.Unmarshal(body, &c))
	assert.Equal(t, "ES256", h["alg"])
	assert.Equal(t, "2026-12", h["kid"])
	assert.Equal(t, "u1", c["sub"])
	assert.Equal(t, "s1", c["sid"])
	assert.Equal(t, true, c["mfa"])
	assert.EqualValues(t, 1_700_000_000, c["auth_time"])
	assert.EqualValues(t, now.Unix(), c["iat"])
	assert.EqualValues(t, now.Add(10*time.Minute).Unix(), c["exp"])
	assert.Equal(t, "https://accounts.example.com", c["iss"])
	assert.Equal(t, "example", c["aud"])
}

func jwksServer(t *testing.T, h http.HandlerFunc) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func remoteVerifier(t *testing.T, url string) *Verifier {
	t.Helper()
	setConfig(t, map[string]any{"issuer": "https://accounts.example.com", "audience": "example", "jwks_url": url})
	v, err := NewVerifier()
	require.NoError(t, err)
	return v
}

func TestRemote_UnreachableIs503(t *testing.T) {
	old := jwksTimeout
	jwksTimeout = 200 * time.Millisecond
	t.Cleanup(func() { jwksTimeout = old })

	a := keySpec{"a", newECKey(t)}
	tok := mustKeys(t, issuerConfig(t, "a", a)).mustSign(t, principal(), time.Now())

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	cases := map[string]string{
		"connection refused": deadURL,
		"http 500": jwksServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}),
		"timeout": jwksServer(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}),
	}
	for name, url := range cases {
		t.Run(name, func(t *testing.T) {
			v := remoteVerifier(t, url)
			start := time.Now()
			_, err := v.Verify(context.Background(), tok)
			var e *api.Error
			require.ErrorAs(t, err, &e)
			assert.Equal(t, http.StatusServiceUnavailable, e.Code)
			assert.Less(t, time.Since(start), 3*time.Second)
		})
	}
}

func TestRemote_BadTokensStay401(t *testing.T) {
	a := keySpec{"a", newECKey(t)}
	url := jwksServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &a.key.PublicKey, KeyID: "a", Algorithm: "ES256", Use: "sig"}}})
	})
	v := remoteVerifier(t, url)
	wrongKey := mustKeys(t, issuerConfig(t, "a", keySpec{"a", newECKey(t)})).mustSign(t, principal(), time.Now())
	unknownKID := mustKeys(t, issuerConfig(t, "z", keySpec{"z", newECKey(t)})).mustSign(t, principal(), time.Now())
	for name, raw := range map[string]string{"signature from another key": wrongKey, "unknown kid": unknownKID} {
		t.Run(name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), raw)
			var e *api.Error
			require.ErrorAs(t, err, &e)
			assert.Equal(t, http.StatusUnauthorized, e.Code)
		})
	}
}

func TestRemote_CachedKeysSurviveOutage(t *testing.T) {
	a := keySpec{"a", newECKey(t)}
	var down atomic.Bool
	url := jwksServer(t, func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &a.key.PublicKey, KeyID: "a", Algorithm: "ES256", Use: "sig"}}})
	})
	v := remoteVerifier(t, url)
	tok := mustKeys(t, issuerConfig(t, "a", a)).mustSign(t, principal(), time.Now())
	_, err := v.Verify(context.Background(), tok)
	require.NoError(t, err)
	down.Store(true)
	_, err = v.Verify(context.Background(), tok)
	require.NoError(t, err)
}

// A JWKS may list keys of other types; only ES256 tokens count.
func TestRemote_OtherAlgorithmRejected(t *testing.T) {
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	url := jwksServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &p384.PublicKey, KeyID: "p384", Algorithm: "ES384", Use: "sig"}}})
	})
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES384,
		Key: jose.JSONWebKey{Key: p384, KeyID: "p384"}}, nil)
	require.NoError(t, err)
	now := time.Now()
	raw, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: "https://accounts.example.com", Subject: "u1", Audience: jwt.Audience{"example"},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(time.Minute)),
	}).Serialize()
	require.NoError(t, err)

	_, err = remoteVerifier(t, url).Verify(context.Background(), raw)
	var e *api.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusUnauthorized, e.Code)
}

// The signature is checked before the expiry (go-oidc v3.22): an expired token of a
// removed key makes the verifier fetch the JWKS once, and is a 401 when the JWKS
// comes back without that key. Only an unreachable JWKS is a 503.
func TestRemote_ExpiredTokenOfRemovedKeyIs401(t *testing.T) {
	a := keySpec{"a", newECKey(t)}
	var fetched atomic.Int32
	url := jwksServer(t, func(w http.ResponseWriter, r *http.Request) {
		fetched.Add(1)
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &a.key.PublicKey, KeyID: "a", Algorithm: "ES256", Use: "sig"}}})
	})
	gone := mustKeys(t, issuerConfig(t, "gone", keySpec{"gone", newECKey(t)})).
		mustSign(t, principal(), time.Now().Add(-time.Hour))
	expired := mustKeys(t, issuerConfig(t, "a", a)).mustSign(t, principal(), time.Now().Add(-time.Hour))
	v := remoteVerifier(t, url)
	for name, raw := range map[string]string{"removed key": gone, "current key": expired} {
		_, err := v.Verify(context.Background(), raw)
		assert.Equal(t, errInvalidToken, err, name)
	}
	assert.Positive(t, fetched.Load())
}
