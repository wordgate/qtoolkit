package authz

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/model"
	"github.com/gin-gonic/gin"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
)

const (
	plainModel = `
[request_definition]
r = sub, obj, act
[policy_definition]
p = sub, obj, act
[policy_effect]
e = some(where (p.eft == allow))
[matchers]
m = r.sub == p.sub && r.obj == p.obj && r.act == p.act
`
	domainModel = `
[request_definition]
r = sub, dom, obj, act
[policy_definition]
p = sub, dom, obj, act
[policy_effect]
e = some(where (p.eft == allow))
[matchers]
m = r.sub == p.sub && r.dom == p.dom && r.obj == p.obj && r.act == p.act
`
)

func enforcer(t *testing.T, text string, policies ...[]string) *casbin.Enforcer {
	t.Helper()
	m, err := model.NewModelFromString(text)
	require.NoError(t, err)
	e, err := casbin.NewEnforcer(m)
	require.NoError(t, err)
	for _, p := range policies {
		_, err := e.AddPolicy(p)
		require.NoError(t, err)
	}
	return e
}

// signer issues access tokens that the configured auth.Verifier accepts.
type signer struct {
	v   *auth.Verifier
	key *ecdsa.PrivateKey
}

func newSigner(t *testing.T) *signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("auth.issuer", "https://accounts.example.com")
	viper.Set("auth.audience", "example")
	viper.Set("auth.keys", []map[string]any{{"kid": "k1", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}})
	v, err := auth.NewVerifier()
	require.NoError(t, err)
	return &signer{v, key}
}

func (s *signer) token(t *testing.T, user string) string {
	t.Helper()
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: s.key, KeyID: "k1"}},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)
	now := time.Now()
	raw, err := jwt.Signed(sig).Claims(jwt.Claims{
		Issuer: "https://accounts.example.com", Subject: user, Audience: jwt.Audience{"example"},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(time.Hour)),
	}).Claims(map[string]any{"sid": "s1", "auth_time": now.Unix()}).Serialize()
	require.NoError(t, err)
	return raw
}

type served struct {
	code int
	body string
	ran  bool
}

// serve calls GET /t/<tenant>/docs as user ("" sends no token) through Required and mw.
func serve(t *testing.T, s *signer, user string, mw gin.HandlerFunc, withAuth bool) served {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var out served
	chain := []gin.HandlerFunc{}
	if withAuth {
		chain = append(chain, s.v.Required())
	}
	chain = append(chain, mw, func(c *gin.Context) { out.ran = true; c.String(200, "ok") })
	r.GET("/t/:tenant/docs", chain...)
	req := httptest.NewRequest("GET", "/t/t1/docs", nil)
	if user != "" {
		req.Header.Set("Authorization", "Bearer "+s.token(t, user))
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	out.code, out.body = w.Code, w.Body.String()
	return out
}

func TestRequire_Allow(t *testing.T) {
	s := newSigner(t)
	e := enforcer(t, plainModel, []string{"alice", "docs", "read"})
	got := serve(t, s, "alice", Require(e, nil, "docs", "read"), true)
	assert.Equal(t, 200, got.code, got.body)
	assert.True(t, got.ran)
}

func TestRequire_DenyIs403(t *testing.T) {
	s := newSigner(t)
	e := enforcer(t, plainModel, []string{"alice", "docs", "read"})
	for name, c := range map[string]struct{ user, obj, act string }{
		"other action": {"alice", "docs", "write"},
		"other object": {"alice", "secrets", "read"},
		"other user":   {"bob", "docs", "read"},
	} {
		t.Run(name, func(t *testing.T) {
			got := serve(t, s, c.user, Require(e, nil, c.obj, c.act), true)
			assert.Equal(t, 403, got.code, got.body)
			assert.Contains(t, got.body, `"code":403`)
			assert.False(t, got.ran)
		})
	}
}

// fake is an enforcer that records what it was asked.
type fake struct {
	casbin.IEnforcer
	args    []any
	calls   int
	allowed bool
	err     error
}

func (f *fake) Enforce(rvals ...any) (bool, error) {
	f.calls++
	f.args = rvals
	return f.allowed, f.err
}

func TestRequire_NoPrincipalIs401(t *testing.T) {
	s := newSigner(t)
	f := &fake{allowed: true}
	// Require without Required before it: nobody has signed in.
	got := serve(t, s, "", Require(f, nil, "docs", "read"), false)
	assert.Equal(t, 401, got.code, got.body)
	assert.Contains(t, got.body, `"code":401`)
	assert.False(t, got.ran)
	assert.Zero(t, f.calls, "the enforcer is not asked about nobody")
}

func TestRequire_EnforcerErrorIs500AndDenied(t *testing.T) {
	s := newSigner(t)
	f := &fake{allowed: true, err: errors.New("policy store down: secret detail")} // true with an error must still deny
	got := serve(t, s, "alice", Require(f, nil, "docs", "read"), true)
	assert.Equal(t, http.StatusInternalServerError, got.code, got.body)
	assert.False(t, got.ran)
	assert.NotContains(t, got.body, "secret detail", "the client does not see the enforcer's error")
}

func TestRequire_NilDomainAsksWithoutOne(t *testing.T) {
	s := newSigner(t)
	f := &fake{allowed: true}
	serve(t, s, "alice", Require(f, nil, "docs", "read"), true)
	assert.Equal(t, []any{"alice", "docs", "read"}, f.args)
}

func TestRequire_DomainPassedThrough(t *testing.T) {
	s := newSigner(t)
	f := &fake{allowed: true}
	byParam := func(c *gin.Context) string { return c.Param("tenant") }
	got := serve(t, s, "alice", Require(f, byParam, "docs", "read"), true)
	assert.Equal(t, 200, got.code)
	assert.Equal(t, []any{"alice", "t1", "docs", "read"}, f.args)

	// with a real model: a grant in one domain is no grant in another
	e := enforcer(t, domainModel, []string{"alice", "t1", "docs", "read"}, []string{"bob", "t2", "docs", "read"})
	assert.Equal(t, 200, serve(t, s, "alice", Require(e, byParam, "docs", "read"), true).code)
	assert.Equal(t, 403, serve(t, s, "bob", Require(e, byParam, "docs", "read"), true).code, "bob is only in t2")
}

// With g(), a policy subject is a user or a role, and Casbin cannot tell them
// apart. A user whose id is a role's name has that role's rights, so roles need a
// prefix that no user id has.
func TestRequire_UserIDEqualToRoleName(t *testing.T) {
	const rbac = `
[request_definition]
r = sub, obj, act
[policy_definition]
p = sub, obj, act
[role_definition]
g = _, _
[policy_effect]
e = some(where (p.eft == allow))
[matchers]
m = g(r.sub, p.sub) && r.obj == p.obj && r.act == p.act
`
	s := newSigner(t)
	for role, want := range map[string]int{"admin": 200, "role:admin": 403} {
		t.Run(role, func(t *testing.T) {
			e := enforcer(t, rbac, []string{role, "docs", "write"})
			// "admin" is nobody's role here: the user just has that id.
			got := serve(t, s, "admin", Require(e, nil, "docs", "write"), true)
			assert.Equal(t, want, got.code, got.body)
		})
	}
}
