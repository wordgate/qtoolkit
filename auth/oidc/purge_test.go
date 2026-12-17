package oidc

import (
	"context"
	"crypto/rand"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (e *env) rows(table string) int64 {
	e.t.Helper()
	var n int64
	require.NoError(e.t, e.db.Table(table).Count(&n).Error)
	return n
}

func TestPurge_Keeps(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	rows := func() [4]int64 {
		return [4]int64{e.rows("oidc_requests"), e.rows("oidc_device_codes"), e.rows("oidc_grants"), e.rows("oidc_refresh_tokens")}
	}
	old := e.signIn()
	e.device("openid")
	e.clock.move(time.Hour)
	tokensOf(t, e.refresh(old.Refresh))
	e.device("openid")
	require.Equal(t, [4]int64{1, 2, 1, 2}, rows())

	require.NoError(t, e.op.Purge(ctx, e.clock.now().Add(-time.Minute)))
	assert.Equal(t, [4]int64{0, 1, 1, 2}, rows(), "the grant lives on without its request")

	e.clock.move(15 * 24 * time.Hour)
	b := e.browser().login("u1", -15*24*time.Hour) // the kit has the real clock
	young := tokensOf(t, e.redeem("cli", b.code("cli", "scope", "openid offline_access")))
	e.clock.move(16 * 24 * time.Hour)
	require.NoError(t, e.op.Purge(ctx, e.clock.now()))
	assert.Equal(t, [4]int64{0, 0, 1, 1}, rows())
	tokensOf(t, e.refresh(young.Refresh))
}

func TestPurge_AgainstTraffic(t *testing.T) {
	e := newEnv(t)
	ctx, stop := context.WithCancel(context.Background())
	var purging sync.WaitGroup
	purging.Add(1)
	purges := 0
	go func() {
		defer purging.Done()
		for ctx.Err() == nil {
			if assert.NoError(t, e.op.Purge(context.Background(), time.Now().Add(-time.Minute))) {
				purges++
			}
		}
	}()
	var work sync.WaitGroup
	var made atomic.Int32
	for range 10 {
		b := e.browser().login("u1", 0)
		work.Add(1)
		go func() {
			defer work.Done()
			for range 10 {
				w := b.do("GET", authorizeURL("cli", "scope", "openid offline_access"), nil)
				to, _ := url.Parse(w.Header().Get("Location"))
				id := to.Query().Get("request")
				w = b.approve(id)
				if !assert.Equal(t, 303, w.Code, w.Body.String()) {
					return
				}
				w = b.do("GET", w.Header().Get("Location"), nil)
				to, _ = url.Parse(w.Header().Get("Location"))
				w = e.redeem("cli", to.Query().Get("code"))
				if !assert.Equal(t, 200, w.Code, w.Body.String()) {
					return
				}
				got := tokensOf(t, w)
				w = e.refresh(got.Refresh)
				if !assert.Equal(t, 200, w.Code, w.Body.String()) {
					return
				}
				// Old rows between the live ones: the IDs are random.
				past := time.Now().UTC().Add(-time.Hour)
				old := grantRow{ID: rand.Text(), UserID: "u1", ClientID: "cli", AuthTime: past, ExpiresAt: past}
				assert.NoError(t, e.db.Create(&old).Error)
				assert.NoError(t, e.db.Create(&refreshRow{TokenHash: hash(old.ID), GrantID: old.ID}).Error)
				made.Add(1)
			}
		}()
	}
	work.Wait()
	stop()
	purging.Wait()
	assert.Greater(t, purges, 5)
	require.NoError(t, e.op.Purge(context.Background(), time.Now().Add(-time.Minute)))
	assert.EqualValues(t, 100, made.Load())
	assert.EqualValues(t, 100, e.rows("oidc_grants"), "the live ones")
	var tokens int64
	require.NoError(t, e.db.Raw("SELECT COUNT(*) FROM oidc_refresh_tokens t JOIN oidc_grants g ON g.id = t.grant_id").Scan(&tokens).Error)
	assert.EqualValues(t, 200, tokens, "and theirs")
}
