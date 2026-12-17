package gormstore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
	"gorm.io/gorm"
)

// Purge runs while a refresh of an expired session has locked its token and is
// about to lock the session. Purge reads the sessions before the tokens, but
// only in the index on expires_at, so it holds no session row that the refresh
// waits for. The share of live sessions may change the plan.
func TestPurge_NoDeadlockWithLockByToken(t *testing.T) {
	for _, live := range []int{0, 2000} {
		t.Run(fmt.Sprintf("live=%d", live), func(t *testing.T) {
			s, db := open(t, "UTC")
			cut := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error {
				for i := range 200 + live {
					id, expires := fmt.Sprintf("s%d", i), cut.Add(-time.Hour)
					if i >= 200 {
						expires = cut.Add(time.Hour)
					}
					if err := tx.CreateSession(auth.Session{ID: id, UserID: "u", AuthTime: cut.Add(-2 * time.Hour), ExpiresAt: expires}); err != nil {
						return err
					}
					if err := tx.AddToken(auth.RefreshToken{Hash: sha256.Sum256([]byte(id)), SessionID: id}); err != nil {
						return err
					}
				}
				return nil
			}))
			require.NoError(t, db.Exec("ANALYZE TABLE auth_sessions, auth_refresh_tokens").Error)

			tokenLocked, proceed := make(chan struct{}), make(chan struct{})
			var once sync.Once
			require.NoError(t, db.Callback().Query().After("gorm:query").Register("pause", func(tx *gorm.DB) {
				if tx.Statement.Table == "auth_refresh_tokens" {
					once.Do(func() { close(tokenLocked); <-proceed })
				}
			}))

			refresh, purge := make(chan error, 1), make(chan error, 1)
			go func() {
				refresh <- s.Tx(context.Background(), func(tx auth.SessionTx) error {
					_, _, err := tx.LockByToken(sha256.Sum256([]byte("s100")))
					return err
				})
			}()
			<-tokenLocked
			go func() { purge <- s.Purge(context.Background(), cut) }()
			select {
			case err := <-purge:
				t.Fatalf("Purge did not wait for the locked token: %v", err)
			case <-time.After(500 * time.Millisecond):
			}
			close(proceed)
			assert.NoError(t, <-refresh)
			assert.NoError(t, <-purge)

			var left int64
			require.NoError(t, db.Raw("SELECT (SELECT COUNT(*) FROM auth_sessions) + (SELECT COUNT(*) FROM auth_refresh_tokens)").Scan(&left).Error)
			assert.EqualValues(t, 2*live, left)
		})
	}
}

// Purge runs while a refresh holds its token and its session and is about to
// store the next token. "expired" is a refresh that arrived just before the end
// of its session. "live" is the neighbour of the purged session in both indexes,
// so its next token goes where Purge has locked the gap.
func TestPurge_NoDeadlockWithRefresh(t *testing.T) {
	for _, id := range []string{"a-expired", "b-live"} {
		t.Run(id, func(t *testing.T) {
			s, db := open(t, "UTC")
			cut := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error {
				for i, sess := range []auth.Session{
					{ID: "a-expired", ExpiresAt: cut.Add(-time.Microsecond)},
					{ID: "b-live", ExpiresAt: cut.Add(time.Microsecond)},
				} {
					sess.UserID, sess.AuthTime = "u", cut.Add(-time.Hour)
					if err := tx.CreateSession(sess); err != nil {
						return err
					}
					if err := tx.AddToken(auth.RefreshToken{Hash: [32]byte{0x80, byte(i)}, SessionID: sess.ID}); err != nil {
						return err
					}
				}
				return nil
			}))
			hash := [32]byte{0x80, 0}
			if id == "b-live" {
				hash[1] = 1
			}

			locked, proceed := make(chan struct{}), make(chan struct{})
			refresh, purge := make(chan error, 1), make(chan error, 1)
			go func() {
				refresh <- s.Tx(context.Background(), func(tx auth.SessionTx) error {
					_, _, err := tx.LockByToken(hash)
					close(locked)
					<-proceed
					if err != nil {
						return err
					}
					if err := tx.MarkUsed(hash, cut); err != nil {
						return err
					}
					return tx.AddToken(auth.RefreshToken{Hash: [32]byte{0x01}, SessionID: id})
				})
			}()
			<-locked
			go func() { purge <- s.Purge(context.Background(), cut) }()
			var early bool
			var purgeErr error
			select {
			case purgeErr = <-purge:
				early = true
			case <-time.After(500 * time.Millisecond):
			}
			if id == "a-expired" {
				assert.False(t, early, "Purge did not wait for the locked token")
			}
			close(proceed)
			assert.NoError(t, <-refresh)
			if !early {
				purgeErr = <-purge
			}
			assert.NoError(t, purgeErr)

			var sessions []string
			require.NoError(t, db.Raw("SELECT id FROM auth_sessions").Scan(&sessions).Error)
			assert.Equal(t, []string{"b-live"}, sessions)
			if id == "a-expired" { // its next token may outlive the session, but is worth nothing
				require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error {
					sess, tok, err := tx.LockByToken([32]byte{0x01})
					assert.Nil(t, sess)
					assert.Nil(t, tok)
					return err
				}))
			}
		})
	}
}
