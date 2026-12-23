package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	driver "github.com/go-sql-driver/mysql"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/auth/gormstore"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	testIssuer = "https://accounts.example.com"
	laptopURI  = "http://127.0.0.1:48123/callback"
	cliURI     = "http://127.0.0.1/callback"
	webURI     = "https://app.example.com/callback"
	webSecret  = "web-secret+/=0123456789"
)

func init() { gin.SetMode(gin.ReleaseMode) }

var packageDir, _ = os.Getwd()

var testDB struct {
	sync.Once
	cfg *driver.Config
	err error
}

// openDB returns a handle of this package's own MariaDB database, with empty tables.
func openDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		if os.Getenv("CI") == "true" {
			t.Fatal("QTOOLKIT_TEST_DSN is not set")
		}
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	testDB.Do(func() {
		cfg, err := driver.ParseDSN(dsn)
		if err != nil {
			testDB.err = err
			return
		}
		name := fmt.Sprintf("%s_%x", cfg.DBName, sha256.Sum256([]byte(packageDir)))[:len(cfg.DBName)+13]
		cfg.DBName = ""
		server, err := gorm.Open(mysql.Open(cfg.FormatDSN()), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			testDB.err = err
			return
		}
		for _, q := range []string{"DROP DATABASE IF EXISTS `" + name + "`", "CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4"} {
			if err := server.Exec(q).Error; err != nil {
				testDB.err = err
				return
			}
		}
		if pool, err := server.DB(); err == nil {
			pool.Close()
		}
		cfg.DBName = name
		testDB.cfg = cfg
	})
	require.NoError(t, testDB.err)
	db, err := gorm.Open(mysql.Open(testDB.cfg.FormatDSN()), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	t.Cleanup(func() {
		if pool, err := db.DB(); err == nil {
			pool.Close()
		}
	})
	return db
}

// Keys are expensive to make, so the tests share them.
var testKeys = struct {
	sync.Mutex
	rsa map[string]*rsa.PrivateKey
}{rsa: map[string]*rsa.PrivateKey{}}

func rsaKey(name string, bits int) *rsa.PrivateKey {
	testKeys.Lock()
	defer testKeys.Unlock()
	if testKeys.rsa[name] == nil {
		k, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			panic(err)
		}
		testKeys.rsa[name] = k
	}
	return testKeys.rsa[name]
}

func pemOf(k crypto.PrivateKey) string {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func ecKey() *ecdsa.PrivateKey {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return k
}

func key(kid string) map[string]any {
	return map[string]any{"kid": kid, "private_key": pemOf(rsaKey(kid, 2048))}
}

func testClients() []map[string]any {
	secret := sha256.Sum256([]byte(webSecret))
	return []map[string]any{
		{"id": "laptop", "name": "Shared laptop", "redirect_uris": []string{laptopURI},
			"scopes": []string{"openid", "email", "org:*", "facts"}, "reauthenticate": true},
		{"id": "cli", "name": "Command line", "redirect_uris": []string{cliURI},
			"scopes": []string{"openid", "email", "offline_access"}, "device": true, "audience": "api"},
		{"id": "web", "name": "Web application", "redirect_uris": []string{webURI},
			"scopes": []string{"openid", "email", "offline_access"}, "secret_sha256": hex.EncodeToString(secret[:])},
		{"id": "desk", "name": "Desktop program", "redirect_uris": []string{cliURI},
			"scopes": []string{"openid", "email", "offline_access"}, "idle_ttl": "2160h"}, // 90 days
	}
}

func setClients(c []map[string]any) { viper.Set("auth.oidc.clients", c) }

func setConfig(t *testing.T) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("auth.issuer", testIssuer)
	viper.Set("auth.audience", "example")
	viper.Set("auth.signing_key", "k1")
	viper.Set("auth.keys", []map[string]any{{"kid": "k1", "private_key": pemOf(ecKey())}})
	viper.Set("auth.oidc.login_url", testIssuer+"/signin")
	viper.Set("auth.oidc.device_url", testIssuer+"/device")
	viper.Set("auth.oidc.signing_key", "a")
	viper.Set("auth.oidc.keys", []map[string]any{key("a")})
	viper.Set("auth.oidc.clients", testClients())
}

// clock is the provider's time: it runs with the real one, moved by an offset.
type clock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *clock) move(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

// users is the service: its two functions can be replaced while a test runs.
type users struct {
	mu       sync.Mutex
	tokens   func(Grant) (TokenClaims, error)
	userInfo func(Grant) (map[string]any, error)
	asked    int // how often Tokens was called
}

func (u *users) set(f func(Grant) (TokenClaims, error)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.tokens = f
}

func (u *users) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.asked
}

type env struct {
	t      *testing.T
	op     *Provider
	kit    *auth.Kit
	db     *gorm.DB
	store  auth.SessionStore
	router *gin.Engine
	clock  *clock
	users  *users
}

type option func(*env)

func newEnv(t *testing.T, opts ...option) *env {
	t.Helper()
	setConfig(t)
	db := openDB(t)
	sessions := gormstore.New(db)
	require.NoError(t, sessions.Migrate())
	e := &env{t: t, db: db, store: sessions, clock: &clock{}, users: &users{}}
	e.users.tokens = func(Grant) (TokenClaims, error) { return TokenClaims{}, nil }
	e.users.userInfo = func(Grant) (map[string]any, error) { return map[string]any{}, nil }
	for _, o := range opts {
		o(e)
	}
	var err error
	e.kit, err = auth.New(e.store)
	require.NoError(t, err)
	e.op, err = New(db, e.store, Users{
		Tokens: func(_ context.Context, g Grant) (TokenClaims, error) {
			e.users.mu.Lock()
			defer e.users.mu.Unlock()
			e.users.asked++
			return e.users.tokens(g)
		},
		UserInfo: func(_ context.Context, g Grant) (map[string]any, error) {
			e.users.mu.Lock()
			defer e.users.mu.Unlock()
			return e.users.userInfo(g)
		},
	})
	require.NoError(t, err)
	e.op.now = e.clock.now
	require.NoError(t, e.op.Migrate())
	for _, table := range []string{"oidc_requests", "oidc_grants", "oidc_refresh_tokens", "oidc_device_codes", "auth_refresh_tokens", "auth_sessions"} {
		require.NoError(t, db.Exec("DELETE FROM "+table).Error)
	}
	e.router = gin.New()
	e.op.Mount(e.router)
	e.pages()
	return e
}

// browser keeps cookies and, once somebody signed in, their access token.
type browser struct {
	e       *env
	cookies map[string]string
	access  string
	session string // ID
}

func (e *env) browser() *browser { return &browser{e: e, cookies: map[string]string{}} }

func (b *browser) do(method, target string, form url.Values, header ...string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	if !strings.HasPrefix(target, "http") {
		target = testIssuer + target
	}
	r := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for name, value := range b.cookies {
		r.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	if b.access != "" {
		r.Header.Set("Authorization", "Bearer "+b.access)
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	b.e.router.ServeHTTP(w, r)
	for _, c := range w.Result().Cookies() {
		b.cookies[c.Name] = c.Value
	}
	return w
}

// login starts a session of the auth kit in this browser; ago moves its sign-in back.
func (b *browser) login(user string, ago time.Duration) *browser {
	b.e.t.Helper()
	tokens, err := b.e.kit.Login(context.Background(), user)
	require.NoError(b.e.t, err)
	p, err := b.e.kit.Verify(context.Background(), tokens.AccessToken)
	require.NoError(b.e.t, err)
	b.access, b.session = tokens.AccessToken, p.SessionID
	if ago != 0 {
		require.NoError(b.e.t, b.e.db.Exec("UPDATE auth_sessions SET auth_time = ? WHERE id = ?",
			time.Now().UTC().Add(-ago), p.SessionID).Error)
	}
	return b
}

// post sends a form without any browser state, as a program does.
func (e *env) post(path string, form url.Values, header ...string) *httptest.ResponseRecorder {
	return e.browser().do("POST", path, form, header...)
}

const verifier = "verifier-0123456789-0123456789-0123456789-0123456789"

func challenge() string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorizeURL is a correct request of the client; change adds, replaces or, with
// an empty value, removes parameters.
func authorizeURL(client string, change ...string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {client}, "state": {"st"}, "nonce": {"n"}, "scope": {"openid"},
		"code_challenge": {challenge()}, "code_challenge_method": {"S256"}}
	q.Set("redirect_uri", map[string]string{"laptop": laptopURI, "cli": "http://127.0.0.1:5555/callback", "desk": "http://127.0.0.1:5556/callback", "web": webURI}[client])
	for i := 0; i+1 < len(change); i += 2 {
		if change[i+1] == "" {
			q.Del(change[i])
		} else {
			q.Set(change[i], change[i+1])
		}
	}
	return "/authorize?" + q.Encode()
}

// authorize sends a correct request and returns the ID with which the sign-in page is opened.
func (b *browser) authorize(client string, change ...string) string {
	b.e.t.Helper()
	w := b.do("GET", authorizeURL(client, change...), nil)
	to := location(b.e.t, w)
	require.Equal(b.e.t, testIssuer+"/signin", to.Scheme+"://"+to.Host+to.Path, "%s", to)
	return to.Query().Get("request")
}

func location(t *testing.T, w *httptest.ResponseRecorder) *url.URL {
	t.Helper()
	require.Contains(t, []int{302, 303}, w.Code, w.Body.String())
	u, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	return u
}

func errorOf(w *httptest.ResponseRecorder) string {
	var e struct{ Error string }
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	return e.Error
}

// pages are the service's pages, answering with JSON instead of HTML.
func (e *env) pages() {
	fail := func(c *gin.Context, err error) bool {
		if err != nil {
			api.Fail(c, err)
		}
		return err != nil
	}
	redirect := func(f func(*gin.Context) (string, error)) gin.HandlerFunc {
		return func(c *gin.Context) {
			if to, err := f(c); !fail(c, err) {
				c.Redirect(http.StatusSeeOther, to)
			}
		}
	}
	e.router.GET("/api/cli/me", e.op.Required("api"), func(c *gin.Context) {
		g, _ := From(c.Request.Context())
		api.OK(c, g)
	})
	e.router.GET("/api/me", e.kit.Required(), func(c *gin.Context) { api.OK(c, "in") })
	device := e.router.Group("/device", e.kit.Optional())
	device.GET("", func(c *gin.Context) {
		if d, err := e.op.Device(c, c.Query("user_code")); !fail(c, err) {
			api.OK(c, d)
		}
	})
	device.POST("/approve", func(c *gin.Context) {
		if !fail(c, e.op.ApproveDevice(c, c.Query("user_code"), "pwd")) {
			api.OK(c, "approved")
		}
	})
	device.POST("/deny", func(c *gin.Context) {
		if !fail(c, e.op.DenyDevice(c, c.Query("user_code"))) {
			api.OK(c, "denied")
		}
	})
	signin := e.router.Group("/signin", e.kit.Optional())
	signin.GET("", func(c *gin.Context) {
		if req, err := e.op.Request(c, c.Query("request")); !fail(c, err) {
			api.OK(c, req)
		}
	})
	signin.POST("/approve", redirect(func(c *gin.Context) (string, error) {
		return e.op.Approve(c, c.Query("request"), c.QueryArray("add"), "pwd")
	}))
	signin.POST("/deny", redirect(func(c *gin.Context) (string, error) { return e.op.Deny(c, c.Query("request")) }))
}

// tokens is a token response.
type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
	Type    string `json:"token_type"`
	Scope   string `json:"scope"`
	Expires uint64 `json:"expires_in"`
}

func tokensOf(t *testing.T, w *httptest.ResponseRecorder) tokens {
	t.Helper()
	require.Equal(t, 200, w.Code, w.Body.String())
	var got tokens
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	return got
}

// part decodes header (0) or claims (1) of a JWT, without checking it.
func part(t *testing.T, token string, i int) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	b, err := base64.RawURLEncoding.DecodeString(parts[i])
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(b, &got))
	return got
}

func keysOf(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }

func redirectOf(client string) string {
	u, _ := url.Parse(authorizeURL(client))
	return u.Query().Get("redirect_uri")
}

// approve posts the sign-in page's form.
func (b *browser) approve(id string, add ...string) *httptest.ResponseRecorder {
	q := url.Values{"request": {id}, "add": add}
	return b.do("POST", "/signin/approve?"+q.Encode(), url.Values{})
}

// code signs in as the browser's user and returns an authorization code.
func (b *browser) code(client string, change ...string) string {
	b.e.t.Helper()
	id := b.authorize(client, change...)
	if client == "laptop" { // wants a new sign-in
		b.login("u1", 0)
	}
	to := location(b.e.t, b.approve(id))
	require.Equal(b.e.t, "/authorize/callback", to.Path)
	back := location(b.e.t, b.do("GET", to.String(), nil))
	require.Equal(b.e.t, "/callback", back.Path)
	require.NotEmpty(b.e.t, back.Query().Get("code"), "%s", back)
	return back.Query().Get("code")
}

func (e *env) redeem(client, code string, change ...string) *httptest.ResponseRecorder {
	f := form("grant_type", "authorization_code", "client_id", client, "redirect_uri", redirectOf(client),
		"code", code, "code_verifier", verifier)
	var header []string
	if client == "web" {
		f.Del("client_id")
		header = basic("web", webSecret)
	}
	for i := 0; i+1 < len(change); i += 2 {
		f.Set(change[i], change[i+1])
	}
	return e.post("/oauth/token", f, header...)
}

// signIn runs the whole code flow of the command-line client for u1.
func (e *env) signIn() tokens {
	e.t.Helper()
	return tokensOf(e.t, e.redeem("cli", e.browser().login("u1", 0).code("cli", "scope", "openid offline_access")))
}

func (e *env) refresh(token string) *httptest.ResponseRecorder { return e.refreshAs("cli", token) }

func (e *env) refreshAs(client, token string) *httptest.ResponseRecorder {
	return e.post("/oauth/token", form("grant_type", "refresh_token", "client_id", client, "refresh_token", token))
}

func (e *env) userInfo(access string) *httptest.ResponseRecorder {
	return e.browser().do("GET", "/userinfo", nil, "Authorization", "Bearer "+access)
}

func (e *env) liveSessions(user string) int64 {
	e.t.Helper()
	var n int64
	require.NoError(e.t, e.db.Table("auth_sessions").Where("user_id = ? AND revoked_at IS NULL", user).Count(&n).Error)
	return n
}

// faulty is a session store that can fail and that can run something in between.
type faulty struct {
	auth.SessionStore
	mu                sync.Mutex
	down              bool
	beforeTx, afterTx func()
}

func (f *faulty) set(change func(*faulty)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *faulty) state() (bool, func(), func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.down, f.beforeTx, f.afterTx
}

var errStore = errors.New("session store: dial tcp 10.0.0.1:3306")

func (f *faulty) Session(ctx context.Context, id string) (*auth.Session, error) {
	if down, _, _ := f.state(); down {
		return nil, errStore
	}
	return f.SessionStore.Session(ctx, id)
}

func (f *faulty) Tx(ctx context.Context, fn func(auth.SessionTx) error) error {
	down, before, after := f.state()
	if down {
		return errStore
	}
	if before != nil {
		before()
	}
	err := f.SessionStore.Tx(ctx, fn)
	if after != nil {
		after()
	}
	return err
}

func withFaults(f *faulty) option {
	return func(e *env) { f.SessionStore = e.store; e.store = f }
}

// broken is a store whose transactions fail.
type broken struct{ auth.SessionStore }

func (broken) Tx(context.Context, func(auth.SessionTx) error) error { return errStore }
