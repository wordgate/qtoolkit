package oidc

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth/gormstore"
)

// The client "desk" has idle_ttl 2160h: 90 days.
const (
	day      = 24 * time.Hour
	deskIdle = 90 * day
)

// desk signs u1 in to the desktop program; the browser signed in some time ago.
func (e *env) desk(ago time.Duration) tokens {
	e.t.Helper()
	b := e.browser().login("u1", ago)
	return tokensOf(e.t, e.redeem("desk", b.code("desk", "scope", "openid offline_access")))
}

// purge runs the daily job at the provider's time.
func (e *env) purge() {
	e.t.Helper()
	require.NoError(e.t, gormstore.New(e.db).Purge(context.Background(), e.clock.now()))
	require.NoError(e.t, e.op.Purge(context.Background(), e.clock.now()))
}

func TestIdle_EachUseStartsTheTimeAgain(t *testing.T) {
	e := newEnv(t)
	got := e.desk(0)
	for range 9 { // two years, and the daily job in between
		e.clock.move(deskIdle - day)
		got = tokensOf(t, e.refreshAs("desk", got.Refresh))
		e.purge()
		assert.Equal(t, 200, e.userInfo(got.Access).Code)
	}
	e.clock.move(deskIdle + time.Minute)
	assert.Equal(t, "invalid_grant", errorOf(e.refreshAs("desk", got.Refresh)))
}

func TestIdle_FromTheApproval(t *testing.T) {
	e := newEnv(t)
	got := e.desk(25 * day)
	e.clock.move(deskIdle - day)
	tokensOf(t, e.refreshAs("desk", got.Refresh))
}

// An access token does not make the time start again: only a refresh does.
func TestIdle_UserInfoIsNoUse(t *testing.T) {
	e := newEnv(t)
	got := e.desk(0)
	assert.Equal(t, 200, e.userInfo(got.Access).Code)
	e.clock.move(deskIdle + time.Minute)
	assert.Equal(t, "invalid_grant", errorOf(e.refreshAs("desk", got.Refresh)))
}

func TestIdle_EndingsStay(t *testing.T) {
	for name, end := range map[string]func(*env, tokens){
		"the person's sessions end": func(e *env, _ tokens) { require.NoError(e.t, e.kit.RevokeUser(context.Background(), "u1")) },
		"the program signs out": func(e *env, got tokens) {
			require.Equal(e.t, 200, e.post("/revoke", form("client_id", "desk", "token", got.Refresh)).Code)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			got := tokensOf(t, e.refreshAs("desk", e.desk(0).Refresh))
			end(e, got)
			assert.Equal(t, "invalid_grant", errorOf(e.refreshAs("desk", got.Refresh)))
			assert.Equal(t, 401, e.userInfo(got.Access).Code)
		})
	}
}

func TestIdle_LateReuseEndsTheGrant(t *testing.T) {
	e := newEnv(t)
	first := e.desk(0)
	second := tokensOf(t, e.refreshAs("desk", first.Refresh))
	e.clock.move(reuseWindow + time.Second)
	assert.Equal(t, "invalid_grant", errorOf(e.refreshAs("desk", first.Refresh)))
	assert.Equal(t, "invalid_grant", errorOf(e.refreshAs("desk", second.Refresh)))
}

// The time is moved before the token is used up: a store that fails costs nothing.
func TestIdle_StoreFails(t *testing.T) {
	f := &faulty{}
	e := newEnv(t, withFaults(f))
	got := e.desk(0)
	good := f.SessionStore
	f.set(func(f *faulty) { f.SessionStore = broken{good} })
	assert.Equal(t, 503, e.refreshAs("desk", got.Refresh).Code)
	f.set(func(f *faulty) { f.SessionStore = good })
	e.clock.move(time.Hour)
	tokensOf(t, e.refreshAs("desk", got.Refresh))
}

// Another client's refresh does not move the time of a grant that is not its own.
func TestIdle_OtherClient(t *testing.T) {
	e := newEnv(t)
	got := e.desk(0)
	e.clock.move(deskIdle - day)
	assert.Equal(t, "invalid_grant", errorOf(e.refreshAs("cli", got.Refresh)))
	e.clock.move(2 * day)
	assert.Equal(t, "invalid_grant", errorOf(e.refreshAs("desk", got.Refresh)))
}
