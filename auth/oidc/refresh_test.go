package oidc

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefresh(t *testing.T) {
	e := newEnv(t)
	first := e.signIn()
	e.users.set(func(Grant) (TokenClaims, error) {
		return TokenClaims{ID: map[string]any{"name": "New"}, Access: map[string]any{"org": "2"}}, nil
	})
	asked := e.users.count()
	w := e.refresh(first.Refresh)
	got := tokensOf(t, w)
	assert.Equal(t, asked+1, e.users.count(), "the service is asked again")
	assert.NotEmpty(t, got.Refresh)
	assert.NotEqual(t, first.Refresh, got.Refresh)
	assert.Equal(t, "openid offline_access", got.Scope)
	before, after := part(t, first.ID, 1), part(t, got.ID, 1)
	assert.Equal(t, []string{"amr", "at_hash", "aud", "auth_time", "azp", "client_id", "exp", "iat", "iss", "name", "sub"}, keysOf(after))
	for _, same := range []string{"sub", "aud", "auth_time", "amr"} {
		assert.Equal(t, before[same], after[same], same)
	}
	assert.Equal(t, "New", after["name"])
	access := part(t, got.Access, 1)
	assert.Equal(t, []any{"cli", "api"}, access["aud"])
	assert.Equal(t, "openid offline_access", access["scope"])
	assert.Equal(t, "2", access["org"])

	// A request for less is accepted, and the answer says what was given.
	w = e.post("/oauth/token", form("grant_type", "refresh_token", "client_id", "cli", "refresh_token", got.Refresh, "scope", "openid"))
	assert.Equal(t, "openid offline_access", tokensOf(t, w).Scope)
	w = e.post("/oauth/token", form("grant_type", "refresh_token", "client_id", "cli", "refresh_token", got.Refresh, "scope", "openid email"))
	assert.Equal(t, "invalid_scope", errorOf(w))
}

func TestRefresh_Window(t *testing.T) {
	e := newEnv(t)
	first := e.signIn()
	second := tokensOf(t, e.refresh(first.Refresh))
	e.clock.move(reuseWindow - 100*time.Millisecond)
	third := tokensOf(t, e.refresh(first.Refresh))
	tokensOf(t, e.refresh(second.Refresh))
	e.clock.move(200 * time.Millisecond)
	// The window runs from the first use: the use in between did not move it.
	assert.Equal(t, "invalid_grant", errorOf(e.refresh(first.Refresh)))
	assert.Equal(t, "invalid_grant", errorOf(e.refresh(third.Refresh)), "the grant has ended")
	assert.Equal(t, 401, e.userInfo(third.Access).Code)
}

// Somebody who opens a request in time and sends its body later comes later.
func TestRefresh_SlowBody(t *testing.T) {
	e := newEnv(t)
	first := e.signIn()
	second := tokensOf(t, e.refresh(first.Refresh))
	body := form("grant_type", "refresh_token", "client_id", "cli", "refresh_token", first.Refresh).Encode()
	r := httptest.NewRequest("POST", testIssuer+"/oauth/token", readFunc(func(p []byte) (int, error) {
		if body == "" {
			return 0, io.EOF
		}
		e.clock.move(reuseWindow + time.Second)
		n := copy(p, body)
		body = body[n:]
		return n, nil
	}))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, r)
	assert.Equal(t, "invalid_grant", errorOf(w))
	assert.Equal(t, 401, e.userInfo(second.Access).Code, "the grant has ended")
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func TestRefresh_Lifetime(t *testing.T) {
	e := newEnv(t)
	token := e.signIn().Refresh
	for range 29 {
		e.clock.move(24 * time.Hour)
		token = tokensOf(t, e.refresh(token)).Refresh
	}
	e.clock.move(48 * time.Hour)
	assert.Equal(t, "invalid_grant", errorOf(e.refresh(token)))
}

// The 30 days run from the sign-in, not from the approval.
func TestRefresh_LifetimeFromSignIn(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", 10*24*time.Hour)
	token := tokensOf(t, e.redeem("cli", b.code("cli", "scope", "openid offline_access"))).Refresh
	e.clock.move(19 * 24 * time.Hour)
	token = tokensOf(t, e.refresh(token)).Refresh
	e.clock.move(2 * 24 * time.Hour)
	assert.Equal(t, "invalid_grant", errorOf(e.refresh(token)))
}

func TestRefresh_ServiceDown(t *testing.T) {
	e := newEnv(t)
	token := e.signIn().Refresh
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, errors.New("dial tcp") })
	assert.Equal(t, 503, e.refresh(token).Code)
	e.clock.move(time.Minute)
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, nil })
	tokensOf(t, e.refresh(token))
}

func TestRefresh_Denied(t *testing.T) {
	e := newEnv(t)
	token := e.signIn().Refresh
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, ErrDenied })
	assert.Equal(t, "invalid_grant", errorOf(e.refresh(token)))
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, nil })
	tokensOf(t, e.refresh(token))
}

func TestRefresh_RevokeFails(t *testing.T) {
	f := &faulty{}
	e := newEnv(t, withFaults(f))
	first := e.signIn()
	second := tokensOf(t, e.refresh(first.Refresh))
	e.clock.move(reuseWindow + time.Second)
	good := f.SessionStore
	f.set(func(f *faulty) { f.SessionStore = broken{good} })
	assert.Equal(t, 503, e.refresh(first.Refresh).Code)
	f.set(func(f *faulty) { f.SessionStore = good })
	assert.Equal(t, 200, e.userInfo(second.Access).Code)
	assert.Equal(t, "invalid_grant", errorOf(e.refresh(first.Refresh)))
	assert.Equal(t, 401, e.userInfo(second.Access).Code)
}

func TestRefresh_OtherClient(t *testing.T) {
	e := newEnv(t)
	token := e.signIn().Refresh
	w := e.post("/oauth/token", form("grant_type", "refresh_token", "refresh_token", token), basic("web", webSecret)...)
	assert.Equal(t, 400, w.Code)
	assert.Equal(t, "invalid_grant", errorOf(w))
	var row refreshRow
	require.NoError(t, e.db.Take(&row).Error)
	assert.Nil(t, row.UsedAt)
	tokensOf(t, e.refresh(token))
}

// A refresh token is not one of the auth kit: it makes no first-party session.
func TestRefresh_NotForTheKit(t *testing.T) {
	e := newEnv(t)
	_, err := e.kit.Refresh(context.Background(), e.signIn().Refresh)
	assert.Error(t, err)
}

func TestRefresh_Parallel(t *testing.T) {
	e := newEnv(t)
	for client, first := range map[string]tokens{"cli": e.signIn(), "desk": e.desk(0)} {
		next := make(chan string, 20)
		var wg sync.WaitGroup
		for range cap(next) {
			wg.Add(1)
			go func() { defer wg.Done(); next <- tokensOf(t, e.refreshAs(client, first.Refresh)).Refresh }()
		}
		wg.Wait()
		// Then each with a token of its own, which nothing but the grant makes wait.
		for range cap(next) {
			wg.Add(1)
			go func() { defer wg.Done(); tokensOf(t, e.refreshAs(client, <-next)) }()
		}
		wg.Wait()
	}
	assert.EqualValues(t, 4, e.liveSessions("u1"))
}

// No step waits for a second connection while it holds one.
func TestRefresh_SmallPool(t *testing.T) {
	e := newEnv(t)
	var tokens []string
	for range 20 {
		tokens = append(tokens, e.signIn().Refresh)
	}
	pool, err := e.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(2)
	done := make(chan int, len(tokens))
	for _, token := range tokens {
		go func() { done <- e.refresh(token).Code }()
	}
	limit := time.After(10 * time.Second)
	for range tokens {
		select {
		case status := <-done:
			assert.Equal(t, 200, status)
		case <-limit:
			t.Fatal("the pool is locked up")
		}
	}
}

func TestRefresh_AgainstRevokeUser(t *testing.T) {
	e := newEnv(t)
	for i := range 100 {
		client, token := "cli", ""
		if i%2 == 0 {
			token = e.signIn().Refresh
		} else {
			client, token = "desk", e.desk(0).Refresh
		}
		var wg sync.WaitGroup
		got := make(chan string, 3)
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if w := e.refreshAs(client, token); w.Code == 200 {
					got <- tokensOf(t, w).Refresh
				} else {
					assert.Equal(t, "invalid_grant", errorOf(w), w.Body.String())
				}
			}()
		}
		wg.Add(1)
		go func() { defer wg.Done(); assert.NoError(t, e.kit.RevokeUser(context.Background(), "u1")) }()
		wg.Wait()
		close(got)
		for next := range got {
			assert.Equal(t, "invalid_grant", errorOf(e.refreshAs(client, next)))
		}
		require.Equal(t, "invalid_grant", errorOf(e.refreshAs(client, token)))
	}
}
