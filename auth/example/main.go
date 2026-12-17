// Command example is a small service that signs users in with the auth kit: log in,
// call a protected route, refresh, log out. It keeps sessions in memory and trusts any
// user name, so it only shows how the pieces fit; a real service checks a password
// (auth.CheckPassword, auth.Limiter) and uses auth/gormstore.
//
//	go run ./example            # then open http://localhost:8080
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/auth"
)

func main() {
	addr := flag.String("addr", "localhost:8080", "listen address")
	flag.Parse()

	// A real service reads these from config.yml (see auth_config.yml); here a key is
	// made on the spot, so every start signs everyone out.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	viper.Set("auth.issuer", "http://"+*addr)
	viper.Set("auth.audience", "example")
	viper.Set("auth.signing_key", "example-1")
	viper.Set("auth.keys", []map[string]any{{"kid": "example-1", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}})

	kit, err := auth.New(newStore())
	if err != nil {
		log.Fatal(err)
	}

	r := gin.Default()
	kit.Mount(r) // POST /auth/refresh, POST /auth/logout, GET /.well-known/jwks.json

	// Log in. A browser asks for cookies, an app takes the tokens from the body.
	// A route that sets cookies must refuse requests from other sites: a form there
	// could otherwise sign the visitor in to somebody else's account (ShouldBindJSON
	// does not insist on a JSON content type).
	cop := http.NewCrossOriginProtection()
	r.POST("/login", func(c *gin.Context) {
		if err := cop.Check(c.Request); err != nil {
			api.Fail(c, api.NewError(http.StatusForbidden, "cross-origin request rejected"))
			return
		}
		var in struct {
			User string `json:"user"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || in.User == "" {
			api.Fail(c, api.Invalid("user", "required"))
			return
		}
		tokens, err := kit.Login(c.Request.Context(), in.User)
		if err != nil {
			api.Fail(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		if c.Query("cookies") == "1" {
			kit.SetCookies(c, tokens)
			api.OK(c, gin.H{"expires_in": tokens.ExpiresIn})
			return
		}
		api.OK(c, gin.H{"access_token": tokens.AccessToken, "refresh_token": tokens.RefreshToken, "expires_in": tokens.ExpiresIn})
	})

	// Required: a valid access token. A revoked session still passes until the token expires.
	r.GET("/me", kit.Required(), func(c *gin.Context) {
		p, _ := auth.From(c.Request.Context())
		api.OK(c, gin.H{"user": p.UserID, "session": p.SessionID})
	})
	// RequireLive also asks the store, so a logout takes effect at once.
	r.GET("/secret", kit.Required(), kit.RequireLive(), func(c *gin.Context) { api.OK(c, "the secret") })

	r.GET("/", func(c *gin.Context) { c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(page)) })

	log.Fatal(r.Run(*addr))
}

const page = `<!doctype html><meta charset=utf-8><title>auth example</title>
<h1>auth example</h1>
<p><input id=user value=ann> <button onclick="call('POST','/login?cookies=1',{user:user.value})">log in</button>
<button onclick="call('GET','/me')">/me</button>
<button onclick="call('GET','/secret')">/secret</button>
<button onclick="call('POST','/auth/refresh')">refresh</button>
<button onclick="call('POST','/auth/logout')">log out</button></p>
<p>cookies visible to scripts: <code id=js></code> (the tokens are HttpOnly, so none)</p>
<pre id=out></pre>
<script>
async function call(method, path, body) {
  const r = await fetch(path, {method, headers: body ? {'Content-Type': 'application/json'} : {}, body: body && JSON.stringify(body)});
  out.textContent = method + ' ' + path + ' -> ' + r.status + '\n' + await r.text() + '\n' + out.textContent;
  js.textContent = JSON.stringify(document.cookie);
}
</script>`

// store is a SessionStore in memory: one lock for everything, which is also what makes
// a transaction trivial. Nothing survives a restart.
type store struct {
	mu       sync.Mutex
	sessions map[string]auth.Session
	tokens   map[[32]byte]auth.RefreshToken
}

func newStore() *store {
	return &store{sessions: map[string]auth.Session{}, tokens: map[[32]byte]auth.RefreshToken{}}
}

func (s *store) Tx(_ context.Context, fn func(auth.SessionTx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sessions, tokens := map[string]auth.Session{}, map[[32]byte]auth.RefreshToken{}
	for k, v := range s.sessions {
		sessions[k] = v
	}
	for k, v := range s.tokens {
		tokens[k] = v
	}
	if err := fn((*tx)(s)); err != nil {
		s.sessions, s.tokens = sessions, tokens
		return err
	}
	return nil
}

func (s *store) Session(_ context.Context, id string) (*auth.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.sessions[id]; ok {
		return &v, nil
	}
	return nil, nil
}

func (s *store) RevokeUser(_ context.Context, userID string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, v := range s.sessions {
		if v.UserID == userID {
			_ = (*tx)(s).Revoke(id, at)
		}
	}
	return nil
}

type tx store

func (t *tx) CreateSession(s auth.Session) error { t.sessions[s.ID] = s; return nil }

func (t *tx) LockByToken(hash [32]byte) (*auth.Session, *auth.RefreshToken, error) {
	tok, ok := t.tokens[hash]
	if !ok {
		return nil, nil, nil
	}
	s := t.sessions[tok.SessionID]
	return &s, &tok, nil
}

func (t *tx) MarkUsed(hash [32]byte, at time.Time) error {
	tok := t.tokens[hash]
	tok.UsedAt = &at
	t.tokens[hash] = tok
	return nil
}

func (t *tx) AddToken(tok auth.RefreshToken) error { t.tokens[tok.Hash] = tok; return nil }

func (t *tx) Revoke(id string, at time.Time) error {
	if s, ok := t.sessions[id]; ok && s.RevokedAt == nil {
		s.RevokedAt = &at
		t.sessions[id] = s
	}
	return nil
}
