package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserInfo(t *testing.T) {
	e := newEnv(t)
	access := e.signIn().Access
	info := func(f func(Grant) (map[string]any, error)) {
		e.users.mu.Lock()
		defer e.users.mu.Unlock()
		e.users.userInfo = f
	}
	info(func(g Grant) (map[string]any, error) {
		assert.Equal(t, "u1", g.UserID)
		assert.Equal(t, []string{"openid", "offline_access"}, g.Scopes)
		return map[string]any{"org_role": "owner", "classes": []string{}}, nil
	})
	want := `{"sub":"u1","org_role":"owner","classes":[]}`
	w := e.userInfo(access)
	require.Equal(t, 200, w.Code)
	assert.JSONEq(t, want, w.Body.String())
	assert.JSONEq(t, want, e.browser().do("POST", "/userinfo", form(), "Authorization", "bearer "+access).Body.String())
	assert.JSONEq(t, want, e.post("/userinfo", form("access_token", access)).Body.String())
	assert.Equal(t, 400, e.browser().do("POST", "/userinfo", form("access_token", access), "Authorization", "Bearer "+access).Code, "twice")

	for name, header := range map[string]string{"none": "", "basic": "Basic " + access, "broken": "Bearer " + access + "x", "two": "Bearer " + access + " x"} {
		var h []string
		if header != "" {
			h = []string{"Authorization", header}
		}
		w := e.browser().do("GET", "/userinfo", nil, h...)
		assert.Equal(t, 401, w.Code, name)
		assert.Equal(t, "invalid_token", errorOf(w), name)
		assert.Equal(t, `Bearer error="invalid_token"`, w.Header().Get("WWW-Authenticate"), name)
	}

	info(func(Grant) (map[string]any, error) { return nil, ErrDenied })
	assert.Equal(t, 401, e.userInfo(access).Code)
	info(func(Grant) (map[string]any, error) { return nil, errors.New("dial tcp") })
	w = e.userInfo(access)
	assert.Equal(t, 503, w.Code)
	assert.JSONEq(t, `{"error":"temporarily_unavailable"}`, w.Body.String())
	info(func(Grant) (map[string]any, error) { return map[string]any{"sub": "u2"}, nil })
	assert.Equal(t, 503, e.userInfo(access).Code, "sub is the kit's")
}

func (e *env) me(access string) (int, Grant) {
	w := e.browser().do("GET", "/api/cli/me", nil, "Authorization", "Bearer "+access)
	var body struct{ Data Grant }
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body.Data
}

func TestRequired(t *testing.T) {
	f := &faulty{}
	e := newEnv(t, withFaults(f))
	got := e.signIn()
	status, g := e.me(got.Access)
	require.Equal(t, 200, status)
	assert.Equal(t, "u1", g.UserID)
	assert.Equal(t, "cli", g.ClientID)
	assert.Equal(t, []string{"openid", "offline_access"}, g.Scopes)
	assert.Equal(t, []string{"pwd"}, g.AMR)
	assert.True(t, strings.HasPrefix(part(t, got.Access, 1)["jti"].(string), g.ID+"."))
	assert.WithinDuration(t, time.Now(), g.AuthTime, time.Minute)

	refuses := func(name, token string) {
		status, _ := e.me(token)
		assert.Equal(t, 401, status, name)
	}
	refuses("ID token", got.ID)
	refuses("nothing", "")
	refuses("refresh token", got.Refresh)
	b := e.browser().login("u1", 0)
	refuses("token of the auth kit", b.access)
	refuses("token for another audience", tokensOf(t, e.redeem("web", b.code("web"))).Access)
	e.clock.move(-tokenTTL - time.Minute)
	refuses("expired", tokensOf(t, e.redeem("cli", b.code("cli"))).Access)
	e.clock.move(tokenTTL + time.Minute)

	f.set(func(f *faulty) { f.down = true })
	status, _ = e.me(got.Access)
	assert.Equal(t, 503, status, "the grant may be fine")
	assert.Equal(t, 503, e.userInfo(got.Access).Code)
}

// The auth kit's middleware refuses the tokens of programs, also when the audiences meet.
func TestKitRefusesOIDCToken(t *testing.T) {
	e := newEnv(t, func(*env) { viper.Set("auth.audience", "cli") })
	got := e.signIn()
	for _, token := range []string{got.Access, got.ID} {
		assert.Equal(t, 401, e.browser().do("GET", "/api/me", nil, "Authorization", "Bearer "+token).Code)
	}
	b := e.browser().login("u1", 0)
	assert.Equal(t, 200, b.do("GET", "/api/me", nil).Code)
}

func TestEndings(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	revoke := func(token string) {
		w := e.post("/revoke", form("client_id", "cli", "token", token))
		assert.Equal(t, 200, w.Code, w.Body.String())
	}
	for name, tc := range map[string]struct {
		end   func(*browser, tokens, Grant)
		alive bool
	}{
		"RevokeUser":    {end: func(*browser, tokens, Grant) { require.NoError(t, e.kit.RevokeUser(ctx, "u1")) }},
		"Revoke":        {end: func(_ *browser, _ tokens, g Grant) { require.NoError(t, e.kit.Revoke(ctx, g.ID)) }},
		"refresh token": {end: func(_ *browser, got tokens, _ Grant) { revoke(got.Refresh) }},
		"access token":  {end: func(_ *browser, got tokens, _ Grant) { revoke(got.Access) }},
		"refresh token, wrong hint": {end: func(_ *browser, got tokens, _ Grant) {
			w := e.post("/revoke", form("client_id", "cli", "token", got.Refresh, "token_type_hint", "access_token"))
			assert.Equal(t, 200, w.Code)
		}},
		"logout of the browser": {alive: true, end: func(b *browser, _ tokens, _ Grant) { require.NoError(t, e.kit.Revoke(ctx, b.session)) }},
	} {
		t.Run(name, func(t *testing.T) {
			b := e.browser().login("u1", 0)
			got := tokensOf(t, e.redeem("cli", b.code("cli", "scope", "openid offline_access")))
			status, g := e.me(got.Access)
			require.Equal(t, 200, status)
			tc.end(b, got, g)
			want := 401
			if tc.alive {
				want = 200
			}
			status, _ = e.me(got.Access)
			assert.Equal(t, want, status)
			assert.Equal(t, want, e.userInfo(got.Access).Code)
			assert.Equal(t, tc.alive, e.refresh(got.Refresh).Code == 200)
		})
	}
}

func TestRevoke_Foreign(t *testing.T) {
	e := newEnv(t)
	got := e.signIn()
	_, g := e.me(got.Access)
	for name, f := range map[string][]string{
		"another client, refresh": {"client_id", "laptop", "token", got.Refresh},
		"another client, access":  {"client_id", "laptop", "token", got.Access},
		"unknown":                 {"client_id", "cli", "token", "x"},
		"the grant's ID alone":    {"client_id", "cli", "token", g.ID + ".x"},
		"an ID token":             {"client_id", "cli", "token", got.ID},
		"nothing":                 {"client_id", "cli"},
	} {
		assert.Equal(t, 200, e.post("/revoke", form(f...)).Code, name)
		assert.Equal(t, 200, e.userInfo(got.Access).Code, name)
	}
}

func TestRevoke_StoreFails(t *testing.T) {
	f := &faulty{}
	e := newEnv(t, withFaults(f))
	got := e.signIn()
	f.set(func(f *faulty) { f.down = true })
	assert.Equal(t, 503, e.post("/revoke", form("client_id", "cli", "token", got.Refresh)).Code)
	f.set(func(f *faulty) { f.down = false })
	assert.Equal(t, 200, e.userInfo(got.Access).Code)
}

// A program that does not wait for the answer, or a thief who hangs up, must not keep
// the grant alive.
func TestEndings_ClientHangsUp(t *testing.T) {
	f := &faulty{}
	e := newEnv(t, withFaults(f))
	send := func(ctx context.Context, path string, body url.Values) {
		r := httptest.NewRequestWithContext(ctx, "POST", testIssuer+path, strings.NewReader(body.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		e.router.ServeHTTP(httptest.NewRecorder(), r)
	}
	for name, tc := range map[string]struct {
		early bool // gone before the request is handled, not only when the grant is ended
		path  string
		body  func(code string, first tokens) url.Values
	}{
		"revoke": {path: "/revoke", body: func(_ string, first tokens) url.Values {
			return form("client_id", "cli", "token", first.Refresh)
		}},
		"revoke, gone at once": {early: true, path: "/revoke", body: func(_ string, first tokens) url.Values {
			return form("client_id", "cli", "token", first.Refresh)
		}},
		"code used twice": {path: "/oauth/token", body: func(code string, _ tokens) url.Values {
			return form("grant_type", "authorization_code", "client_id", "cli", "code", code,
				"redirect_uri", cliURI, "code_verifier", verifier)
		}},
		"old refresh token": {path: "/oauth/token", body: func(_ string, first tokens) url.Values {
			return form("grant_type", "refresh_token", "client_id", "cli", "refresh_token", first.Refresh)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			code := e.browser().login("u1", 0).code("cli", "scope", "openid offline_access")
			first := tokensOf(t, e.redeem("cli", code))
			second := tokensOf(t, e.refresh(first.Refresh))
			e.clock.move(reuseWindow + time.Second)
			require.Equal(t, 200, e.userInfo(second.Access).Code)

			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			if tc.early {
				hangUp()
			}
			f.set(func(f *faulty) { f.beforeTx = hangUp })
			send(ctx, tc.path, tc.body(code, first))
			f.set(func(f *faulty) { f.beforeTx = nil })

			assert.Error(t, ctx.Err(), "the test did not get as far as the hang-up")
			assert.Equal(t, 401, e.userInfo(second.Access).Code)
		})
	}
}

// Verify is Required without the answer, for a service whose protocol has its own
// error format.
func TestVerify(t *testing.T) {
	f := &faulty{}
	e := newEnv(t, withFaults(f))
	got := e.signIn()
	verify := func(token string) (Grant, error) {
		r := httptest.NewRequest("GET", "/api/x", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return e.op.Verify(r, "cli")
	}
	g, err := verify(got.Access)
	require.NoError(t, err)
	assert.Equal(t, "u1", g.UserID)
	assert.Equal(t, "cli", g.ClientID)

	b := e.browser().login("u1", 0)
	invalid := map[string]string{
		"ID token": got.ID, "nothing": "", "refresh token": got.Refresh, "token of the auth kit": b.access,
		"token for another audience": tokensOf(t, e.redeem("web", b.code("web"))).Access,
	}
	e.clock.move(-tokenTTL - time.Minute)
	invalid["expired"] = tokensOf(t, e.redeem("cli", b.code("cli"))).Access
	e.clock.move(tokenTTL + time.Minute)
	for name, token := range invalid {
		g, err := verify(token)
		assert.ErrorIs(t, err, ErrInvalidToken, name)
		assert.Zero(t, g, name)
	}

	f.set(func(f *faulty) { f.down = true })
	_, err = verify(got.Access)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInvalidToken, "the grant may be fine")
}
