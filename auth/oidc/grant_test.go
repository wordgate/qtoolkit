package oidc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/go-jose/go-jose/v4"
)

func TestCodeFlow_Golden(t *testing.T) {
	e := newEnv(t)
	e.users.set(func(g Grant) (TokenClaims, error) {
		return TokenClaims{ID: map[string]any{"name": "Jane", "email": "jane@example.com", "email_verified": true, "login_name": "jane@school.example"},
			Access: map[string]any{"org": "1"}}, nil
	})
	for _, tc := range []struct {
		client, scope, granted string
		aud                    []any
		refresh                bool
	}{
		{"laptop", "openid email org:1 facts other", "openid email org:1 facts", []any{"laptop"}, false},
		{"cli", "openid email offline_access", "openid email offline_access", []any{"cli", "api"}, true},
		{"cli", "openid", "openid", []any{"cli", "api"}, false},
		{"web", "openid email", "openid email", []any{"web"}, false},
	} {
		t.Run(tc.client+" "+tc.scope, func(t *testing.T) {
			b := e.browser().login("u1", 0)
			code := b.code(tc.client, "scope", tc.scope)
			now := time.Now().Unix()
			w := e.redeem(tc.client, code)
			got := tokensOf(t, w)
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			assert.Equal(t, "Bearer", got.Type)
			assert.InDelta(t, 600, got.Expires, 2)
			assert.Equal(t, tc.granted, got.Scope)
			assert.Equal(t, tc.refresh, got.Refresh != "")

			s, err := e.store.Session(context.Background(), b.session)
			require.NoError(t, err)
			for _, token := range []string{got.Access, got.ID} {
				h := part(t, token, 0)
				assert.Equal(t, "RS256", h["alg"])
				assert.Equal(t, "a", h["kid"])
				c := part(t, token, 1)
				assert.Equal(t, testIssuer, c["iss"])
				assert.Equal(t, "u1", c["sub"])
				assert.Equal(t, tc.client, c["client_id"])
				assert.Equal(t, []any{"pwd"}, c["amr"])
				assert.EqualValues(t, s.AuthTime.Unix(), c["auth_time"])
				assert.InDelta(t, now, c["iat"], 2)
				assert.InDelta(t, now+600, c["exp"], 2)
			}

			id := part(t, got.ID, 1)
			assert.Equal(t, []string{"amr", "at_hash", "aud", "auth_time", "azp", "c_hash", "client_id", "email", "email_verified", "exp",
				"iat", "iss", "login_name", "name", "nonce", "sub"}, keysOf(id))
			assert.Equal(t, []any{tc.client}, id["aud"], "the client only, or it would be accepted as an access token")
			assert.Equal(t, tc.client, id["azp"])
			assert.Equal(t, "n", id["nonce"])
			assert.Equal(t, "jane@example.com", id["email"])
			assert.Equal(t, true, id["email_verified"])
			atHash, _ := oidc.ClaimHash(got.Access, jose.RS256)
			cHash, _ := oidc.ClaimHash(code, jose.RS256)
			assert.Equal(t, atHash, id["at_hash"])
			assert.Equal(t, cHash, id["c_hash"])

			access := part(t, got.Access, 1)
			assert.Equal(t, []string{"amr", "aud", "auth_time", "client_id", "exp", "iat", "iss", "jti", "nbf", "org", "scope", "sub"}, keysOf(access))
			assert.Equal(t, tc.aud, access["aud"])
			assert.Equal(t, tc.granted, access["scope"])
		})
	}
}

func TestCodeFlow_StoresOnlyHashes(t *testing.T) {
	e := newEnv(t)
	code := e.browser().login("u1", 0).code("cli", "scope", "openid offline_access")
	got := tokensOf(t, e.redeem("cli", code))
	var request requestRow
	require.NoError(t, e.db.Take(&request).Error)
	assert.Equal(t, hash(code), request.CodeHash)
	var refresh refreshRow
	require.NoError(t, e.db.Take(&refresh).Error)
	assert.Equal(t, hash(got.Refresh), refresh.TokenHash)
}

func TestTokens_ReservedClaim(t *testing.T) {
	e := newEnv(t)
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	for _, claims := range []TokenClaims{
		{ID: map[string]any{"sub": "u2"}}, {ID: map[string]any{"aud": "api"}}, {ID: map[string]any{"jti": "x"}},
		{Access: map[string]any{"scope": "admin"}}, {Access: map[string]any{"aud": "other"}},
	} {
		e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, nil })
		code := e.browser().login("u1", 0).code("cli")
		e.users.set(func(Grant) (TokenClaims, error) { return claims, nil })
		log.Reset()
		w := e.redeem("cli", code)
		assert.Equal(t, 503, w.Code)
		for name := range claims.ID {
			assert.Contains(t, log.String(), name)
		}
		for name := range claims.Access {
			assert.Contains(t, log.String(), name)
		}
	}
}

func TestApprove_Refusals(t *testing.T) {
	e := newEnv(t)

	b := e.browser()
	assert.Equal(t, 401, b.approve(b.authorize("cli")).Code, "nobody is signed in")

	b = e.browser().login("u1", time.Second)
	assert.Equal(t, 401, b.approve(b.authorize("laptop")).Code, "not signed in again")

	b = e.browser().login("u1", 0)
	id := b.authorize("cli")
	require.Equal(t, 303, b.approve(id).Code)
	assert.Equal(t, 409, b.approve(id).Code, "twice")
	_, status := b.request(id)
	assert.Equal(t, 409, status)

	id = b.authorize("cli")
	other := e.browser().login("u2", 0)
	assert.Equal(t, 404, other.approve(id).Code, "another browser")

	id = b.authorize("cli")
	live := e.liveSessions("u1")
	e.users.set(func(g Grant) (TokenClaims, error) {
		assert.Equal(t, "u1", g.UserID)
		assert.Equal(t, "cli", g.ClientID)
		assert.Equal(t, []string{"openid"}, g.Scopes)
		return TokenClaims{}, ErrDenied
	})
	assert.Equal(t, 403, b.approve(id).Code)
	assert.Equal(t, live, e.liveSessions("u1"), "no session was made")
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, errors.New("dsn root:pw") })
	w := b.approve(id)
	assert.Equal(t, 500, w.Code)
	assert.NotContains(t, w.Body.String(), "root:pw")
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, nil })
	assert.Equal(t, 303, b.approve(id).Code, "the request is still open")

	id = b.authorize("cli")
	e.clock.move(requestTTL + time.Second)
	assert.Equal(t, 410, b.approve(id).Code, "expired")
}

func TestApprove_Hint(t *testing.T) {
	e := newEnv(t)
	hint := tokensOf(t, e.redeem("web", e.browser().login("u1", 0).code("web"))).ID

	b := e.browser().login("u1", 0)
	req, _ := b.request(b.authorize("web", "id_token_hint", hint))
	assert.False(t, req.SignIn)

	b = e.browser().login("u2", 0)
	id := b.authorize("web", "id_token_hint", hint)
	req, _ = b.request(id)
	assert.True(t, req.SignIn)
	assert.Equal(t, 401, b.approve(id).Code, "the program expects u1")
}

func TestApprove_Silent(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", time.Hour)
	to := location(t, b.approve(b.authorize("web", "prompt", "none")))
	assert.Equal(t, "/authorize/callback", to.Path)
	assert.NotEmpty(t, location(t, b.do("GET", to.String(), nil)).Query().Get("code"))

	for name, b := range map[string]*browser{"guest": e.browser(), "too old": e.browser().login("u1", time.Hour)} {
		id := b.authorize("web", "prompt", "none", "max_age", "60")
		to = location(t, b.approve(id))
		assert.Equal(t, "app.example.com", to.Host, name)
		assert.Equal(t, url.Values{"error": {"login_required"}, "state": {"st"}}, to.Query(), name)
		assert.Equal(t, 409, b.approve(id).Code, "the program has its answer")
	}

	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, ErrDenied })
	to = location(t, b.approve(b.authorize("web", "prompt", "none")))
	assert.Equal(t, url.Values{"error": {"access_denied"}, "state": {"st"}}, to.Query())
}

func TestDeny(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	id := b.authorize("cli")
	to := location(t, b.do("POST", "/signin/deny?request="+id, url.Values{}))
	assert.Equal(t, "127.0.0.1:5555", to.Host)
	assert.Equal(t, url.Values{"error": {"access_denied"}, "state": {"st"}}, to.Query())
	b.login("u1", 0)
	assert.Equal(t, 409, b.approve(id).Code)
	assert.Equal(t, 409, b.do("POST", "/signin/deny?request="+id, url.Values{}).Code)

	id = b.authorize("cli")
	require.Equal(t, 303, b.approve(id).Code)
	assert.Equal(t, 409, b.do("POST", "/signin/deny?request="+id, url.Values{}).Code)
	assert.Equal(t, 404, e.browser().do("POST", "/signin/deny?request="+b.authorize("cli"), url.Values{}).Code)
}

func TestCallback(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", 0)
	id := b.authorize("cli")
	to := location(t, b.do("GET", "/authorize/callback?id="+id, nil))
	assert.Equal(t, "interaction_required", to.Query().Get("error"), "not approved")

	callback := location(t, b.approve(id)).String()
	assert.Equal(t, 404, e.browser().do("GET", callback, nil).Code, "another browser")
	assert.Equal(t, 404, b.do("GET", "/authorize/callback?id=unknown", nil).Code)

	// Loading the address again replaces the code, as long as none was used.
	first := location(t, b.do("GET", callback, nil)).Query().Get("code")
	second := location(t, b.do("GET", callback, nil)).Query().Get("code")
	assert.Equal(t, "invalid_grant", errorOf(e.redeem("cli", first)))
	tokensOf(t, e.redeem("cli", second))
	to = location(t, b.do("GET", callback, nil))
	assert.Equal(t, "invalid_request", to.Query().Get("error"))
	assert.Empty(t, to.Query().Get("code"))
}

func TestCode_Reuse(t *testing.T) {
	e := newEnv(t)
	code := e.browser().login("u1", 0).code("cli", "scope", "openid offline_access")
	got := tokensOf(t, e.redeem("cli", code))
	require.Equal(t, 200, e.userInfo(got.Access).Code)

	w := e.redeem("cli", code)
	assert.Equal(t, 400, w.Code)
	assert.Equal(t, "invalid_grant", errorOf(w))
	assert.Equal(t, 401, e.userInfo(got.Access).Code)
	assert.Equal(t, "invalid_grant", errorOf(e.refresh(got.Refresh)))
	assert.EqualValues(t, 1, e.liveSessions("u1"), "the browser stays signed in")
}

// The reuse is noticed, but the grant cannot be ended: that is not a refusal.
func TestCode_ReuseWhileStoreFails(t *testing.T) {
	f := &faulty{}
	e := newEnv(t, withFaults(f))
	code := e.browser().login("u1", 0).code("cli", "scope", "openid offline_access")
	got := tokensOf(t, e.redeem("cli", code))
	// The read before the transaction works and the revoke does not.
	f.set(func(f *faulty) {
		f.beforeTx = func() { f.set(func(f *faulty) { f.SessionStore = broken{f.SessionStore} }) }
	})
	good := f.SessionStore
	assert.Equal(t, 503, e.redeem("cli", code).Code)
	f.set(func(f *faulty) { f.SessionStore, f.beforeTx = good, nil })
	require.Equal(t, 200, e.userInfo(got.Access).Code)
	assert.Equal(t, "invalid_grant", errorOf(e.redeem("cli", code)))
	assert.Equal(t, 401, e.userInfo(got.Access).Code)
}

// The callback is loaded again while the first code is being redeemed: that code
// is replaced, not spent twice (spec/GrantApproval.tla).
func TestCode_ReplacedMeanwhile(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", 0)
	callback := location(t, b.approve(b.authorize("cli", "scope", "openid offline_access"))).String()
	load := func() string { return location(t, b.do("GET", callback, nil)).Query().Get("code") }
	first, second := load(), ""
	// Users.Tokens is asked between the read of a code and its spending.
	e.users.set(func(Grant) (TokenClaims, error) {
		if second == "" {
			second = load()
		}
		return TokenClaims{}, nil
	})

	assert.Equal(t, "invalid_grant", errorOf(e.redeem("cli", first)))
	got := tokensOf(t, e.redeem("cli", second))
	assert.Equal(t, 200, e.userInfo(got.Access).Code, "the grant lives")
}

func TestCode_Parallel(t *testing.T) {
	e := newEnv(t)
	for range 5 {
		code := e.browser().login("u1", 0).code("cli", "scope", "openid offline_access")
		var wg sync.WaitGroup
		var mu sync.Mutex
		var won []tokens
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if w := e.redeem("cli", code); w.Code == 200 {
					mu.Lock()
					defer mu.Unlock()
					won = append(won, tokensOf(t, w))
				} else {
					assert.Equal(t, "invalid_grant", errorOf(w))
				}
			}()
		}
		wg.Wait()
		require.Len(t, won, 1)
		assert.Equal(t, 401, e.userInfo(won[0].Access).Code, "the grant has ended")
		assert.Equal(t, "invalid_grant", errorOf(e.refresh(won[0].Refresh)))
	}
}

func TestCode_Checks(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", 0)
	for name, change := range map[string][]string{
		"wrong verifier": {"code_verifier", verifier + "x"},
		"other redirect": {"redirect_uri", "http://127.0.0.1:5556/callback"},
		"other client":   {"client_id", "laptop"},
	} {
		code := b.code("cli")
		w := e.redeem("cli", code, change...)
		assert.Equal(t, 400, w.Code, name)
		assert.Equal(t, "invalid_grant", errorOf(w), name)
		assert.NotEqual(t, 200, e.redeem("cli", code).Code, "%s: the code is spent", name)
	}
	code := b.code("cli")
	w := e.post("/oauth/token", form("grant_type", "authorization_code", "client_id", "cli", "redirect_uri", redirectOf("cli"), "code", code))
	assert.Equal(t, 400, w.Code, "no verifier")

	code = b.code("cli")
	e.clock.move(codeTTL - time.Second)
	tokensOf(t, e.redeem("cli", code))
	code = b.code("cli")
	e.clock.move(codeTTL)
	assert.Equal(t, "invalid_grant", errorOf(e.redeem("cli", code)))

	code = b.code("web")
	w = e.post("/oauth/token", form("grant_type", "authorization_code", "client_id", "web", "redirect_uri", webURI, "code", code, "code_verifier", verifier))
	assert.Equal(t, 401, w.Code, "without the secret")
	tokensOf(t, e.redeem("web", code)) // and the code is not spent
}

// When the service cannot answer, the code stays good and the program tries again.
func TestCode_ServiceDown(t *testing.T) {
	e := newEnv(t)
	code := e.browser().login("u1", 0).code("cli")
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, errors.New("users: dial tcp") })
	w := e.redeem("cli", code)
	assert.Equal(t, 503, w.Code)
	assert.NotContains(t, w.Body.String(), "dial")
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, nil })
	tokensOf(t, e.redeem("cli", code))

	code = e.browser().login("u1", 0).code("cli")
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, ErrDenied })
	assert.Equal(t, "invalid_grant", errorOf(e.redeem("cli", code)))
}

// Somebody ends the user's sessions while an approval runs: before the grant's
// session exists and after it. Nothing survives (spec/GrantApproval.tla).
func TestApprove_SessionEndsMeanwhile(t *testing.T) {
	f := &faulty{}
	e := newEnv(t, withFaults(f))
	end := func() {
		f.set(func(f *faulty) { f.beforeTx, f.afterTx = nil, nil })
		require.NoError(t, e.kit.RevokeUser(context.Background(), "u1"))
	}
	for name, set := range map[string]func(*faulty){
		"before": func(f *faulty) { f.beforeTx = end },
		"after":  func(f *faulty) { f.afterTx = end },
	} {
		b := e.browser().login("u1", 0)
		id := b.authorize("cli", "scope", "openid offline_access")
		f.set(set)
		assert.Equal(t, 401, b.approve(id).Code, name)
		assert.Zero(t, e.liveSessions("u1"), name)
		var n int64
		require.NoError(t, e.db.Table("oidc_grants").Count(&n).Error)
		assert.Zero(t, n, name)
	}
}

// The same with a real database and no order imposed.
func TestApprove_AgainstRevokeUser(t *testing.T) {
	e := newEnv(t)
	for range 50 {
		b := e.browser().login("u1", 0)
		id := b.authorize("cli", "scope", "openid offline_access")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); b.approve(id) }()
		go func() { defer wg.Done(); assert.NoError(t, e.kit.RevokeUser(context.Background(), "u1")) }()
		wg.Wait()
		require.Zero(t, e.liveSessions("u1"))
	}
}

func TestApprove_TwiceAtOnce(t *testing.T) {
	e := newEnv(t)
	for range 10 {
		b := e.browser().login("u1", 0)
		id := b.authorize("cli")
		before := e.liveSessions("u1")
		var wg sync.WaitGroup
		status := make([]int, 5)
		for i := range status {
			wg.Add(1)
			// A copy: the cookies of one browser are not for parallel use.
			tab := &browser{e: e, cookies: map[string]string{browserCookie: b.cookies[browserCookie]}, access: b.access}
			go func() { defer wg.Done(); status[i] = tab.approve(id).Code }()
		}
		wg.Wait()
		assert.ElementsMatch(t, []int{303, 409, 409, 409, 409}, status)
		assert.Equal(t, before+1, e.liveSessions("u1"), "one session for the grant")
	}
}

func TestApprove_KeepsMFA(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", 0)
	require.NoError(t, e.db.Exec("UPDATE auth_sessions SET mfa = 1").Error)
	b.code("cli")
	var n int64
	require.NoError(t, e.db.Table("auth_sessions").Where("mfa = 1").Count(&n).Error)
	assert.EqualValues(t, 2, n)
}

func TestApprove_AddedScopes(t *testing.T) {
	e := newEnv(t)
	var seen []string
	e.users.set(func(g Grant) (TokenClaims, error) { seen = g.Scopes; return TokenClaims{}, nil })
	b := e.browser()
	id := b.authorize("laptop", "scope", "openid email")
	b.login("u1", 0)
	to := location(t, b.approve(id, "org:7", "email"))
	require.Equal(t, "/authorize/callback", to.Path)
	back := location(t, b.do("GET", to.String(), nil))
	got := tokensOf(t, e.redeem("laptop", back.Query().Get("code")))
	assert.Equal(t, []string{"openid", "email", "org:7"}, seen, "requested first, each once")
	assert.Equal(t, "openid email org:7", got.Scope)
	assert.Equal(t, "openid email org:7", part(t, got.Access, 1)["scope"])
}

func TestApprove_AddedScopeNotRegistered(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	id := b.authorize("laptop", "scope", "openid")
	b.login("u1", 0)
	assert.Equal(t, 500, b.approve(id, "org:7", "admin").Code)
	var n int64
	require.NoError(t, e.db.Table("oidc_grants").Count(&n).Error)
	assert.Zero(t, n)
	_, status := b.request(id)
	assert.Equal(t, 200, status, "the request is still open")
	assert.Equal(t, 303, b.approve(id, "org:7").Code)
}
