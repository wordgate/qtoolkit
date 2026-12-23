package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/auth/gormstore"
	"gorm.io/gorm"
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

// Each refresh moves the end of a grant in both tables while a job deletes by it.
// No other row ends sooner than the grants in use, so the job's scan reaches these.
func TestPurge_AgainstIdleGrants(t *testing.T) {
	for name, job := range map[string]func(*env) func(context.Context, time.Time) error{
		"sessions": func(e *env) func(context.Context, time.Time) error { return gormstore.New(e.db).Purge },
		"grants":   func(e *env) func(context.Context, time.Time) error { return e.op.Purge },
	} {
		t.Run(name, func(t *testing.T) { purgeAgainstIdleGrants(t, job) })
	}
}

func purgeAgainstIdleGrants(t *testing.T, job func(*env) func(context.Context, time.Time) error) {
	e := newEnv(t)
	var last [10]string
	for i := range last {
		last[i] = e.desk(0).Refresh
	}
	require.NoError(t, e.db.Exec("DELETE FROM auth_sessions WHERE id NOT IN (SELECT id FROM oidc_grants)").Error)

	ctx, stop := context.WithCancel(context.Background())
	var purging, work sync.WaitGroup
	purge, purges := job(e), 0
	purging.Add(1)
	go func() {
		defer purging.Done()
		for ctx.Err() == nil {
			if assert.NoError(t, purge(context.Background(), time.Now().Add(-time.Minute))) {
				purges++
			}
		}
	}()
	for i := range last {
		work.Add(1)
		go func() {
			defer work.Done()
			for range 40 {
				w := e.refreshAs("desk", last[i])
				if !assert.Equal(t, 200, w.Code, w.Body.String()) {
					return
				}
				last[i] = tokensOf(t, w).Refresh
				past := time.Now().UTC().Add(-time.Hour)
				old := grantRow{ID: rand.Text(), UserID: "u1", ClientID: "desk", AuthTime: past, ExpiresAt: past}
				assert.NoError(t, e.db.Create(&old).Error)
				assert.NoError(t, e.db.Create(&refreshRow{TokenHash: hash(old.ID), GrantID: old.ID}).Error)
				assert.NoError(t, e.store.Tx(context.Background(), func(tx auth.SessionTx) error {
					if err := tx.CreateSession(auth.Session{ID: old.ID, UserID: "u1", AuthTime: past, ExpiresAt: past}); err != nil {
						return err
					}
					return tx.AddToken(auth.RefreshToken{Hash: sha256.Sum256([]byte(old.ID)), SessionID: old.ID})
				}))
			}
		}()
	}
	work.Wait()
	stop()
	purging.Wait()
	assert.Greater(t, purges, 5)
	for _, token := range last {
		assert.Equal(t, 200, e.refreshAs("desk", token).Code)
	}
}

// A refresh that arrived before the end of its grant moves it while Purge waits for
// its token: the grant and its token stay.
func TestPurge_KeepsAGrantMovedMeanwhile(t *testing.T) {
	e := newEnv(t)
	now := time.Now().UTC()
	g := grantRow{ID: rand.Text(), UserID: "u1", ClientID: "desk", AuthTime: now.Add(-day), ExpiresAt: now.Add(-time.Hour)}
	require.NoError(t, e.db.Create(&g).Error)
	require.NoError(t, e.db.Create(&refreshRow{TokenHash: hash(g.ID), GrantID: g.ID}).Error)

	purge := make(chan error, 1)
	require.NoError(t, e.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&refreshRow{}).Where("token_hash = ?", hash(g.ID)).Update("used_at", now).Error; err != nil {
			return err
		}
		go func() { purge <- e.op.Purge(context.Background(), now) }()
		select {
		case err := <-purge:
			t.Fatalf("Purge did not wait for the locked token: %v", err)
		case <-time.After(500 * time.Millisecond):
		}
		return tx.Model(&grantRow{}).Where("id = ?", g.ID).Update("expires_at", now.Add(deskIdle)).Error
	}))
	require.NoError(t, <-purge)
	assert.EqualValues(t, 1, e.rows("oidc_grants"))
	assert.EqualValues(t, 1, e.rows("oidc_refresh_tokens"))
}
