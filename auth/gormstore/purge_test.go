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

// Purge runs again and again while live sessions are extended, half of them
// behind a LockByToken as in a refresh. The live ones start just past the cut,
// next to the expired ones in both indexes, and Extend moves their entry in the
// index on expires_at, which Purge scans. The share of live sessions may change
// the plan.
func TestPurge_NoDeadlockWithExtend(t *testing.T) {
	for _, filler := range []int{0, 2000} {
		t.Run(fmt.Sprintf("filler=%d", filler), func(t *testing.T) {
			s, db := open(t, "UTC")
			ctx := context.Background()
			cut := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			add := func(id string, expires time.Time) error {
				return s.Tx(ctx, func(tx auth.SessionTx) error {
					if err := tx.CreateSession(auth.Session{ID: id, UserID: "u", AuthTime: cut.Add(-time.Hour), ExpiresAt: expires}); err != nil {
						return err
					}
					return tx.AddToken(auth.RefreshToken{Hash: sha256.Sum256([]byte(id)), SessionID: id})
				})
			}
			ends := map[string]time.Time{} // of the live sessions
			for i := range filler {
				id := fmt.Sprintf("filler%d", i)
				ends[id] = cut.Add(24 * time.Hour)
				require.NoError(t, add(id, ends[id]))
			}
			require.NoError(t, db.Exec("ANALYZE TABLE auth_sessions, auth_refresh_tokens").Error)

			const rounds, parallel, steps = 10, 16, 10
			top := cut.Add(steps * time.Second)
			for round := range rounds {
				ids := make([]string, parallel)
				for i := range ids {
					ids[i] = fmt.Sprintf("r%02d-%02d-live", round, i)
					ends[ids[i]] = top
					require.NoError(t, add(ids[i], cut.Add(time.Duration(i+1)*time.Microsecond)))
				}
				start := make(chan struct{})
				var wg sync.WaitGroup
				errs := make([]error, parallel)
				for i, id := range ids {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						// Up to top, then an earlier end, which must change nothing.
						for step := 1; step <= steps+1 && errs[i] == nil; step++ {
							until := cut.Add(time.Duration(step) * time.Second)
							if step > steps {
								until = cut.Add(time.Second)
							}
							errs[i] = s.Tx(ctx, func(tx auth.SessionTx) error {
								if i%2 == 0 {
									if _, _, err := tx.LockByToken(sha256.Sum256([]byte(id))); err != nil {
										return err
									}
								}
								return tx.Extend(id, until)
							})
						}
					}()
				}
				extended := make(chan struct{})
				go func() { wg.Wait(); close(extended) }()

				close(start)
				deadline := time.After(time.Minute)
				for batch, done := 0, false; !done; batch++ {
					// Expired sessions between the live ones, for this Purge.
					for i := range parallel {
						require.NoError(t, add(fmt.Sprintf("r%02d-%02d-old%d", round, i, batch), cut.Add(-time.Microsecond)))
					}
					require.NoError(t, s.Purge(ctx, cut))
					select {
					case <-extended:
						done = true
					case <-deadline:
						t.Fatal("the extends did not finish")
					default:
					}
				}
				for _, err := range errs {
					require.NoError(t, err)
				}
			}

			var rows []sessionRow
			require.NoError(t, db.Find(&rows).Error)
			got := map[string]time.Time{}
			for _, r := range rows {
				got[r.ID] = r.ExpiresAt.UTC()
			}
			assert.Equal(t, ends, got, "the live sessions with their new ends, and no expired one")
			var tokens int64
			require.NoError(t, db.Model(&tokenRow{}).Count(&tokens).Error)
			assert.EqualValues(t, len(ends), tokens)
		})
	}
}

// A refresh that arrived before the end of its session extends it while Purge
// waits for its token: the session and its token stay.
func TestPurge_KeepsASessionExtendedMeanwhile(t *testing.T) {
	s, db := open(t, "UTC")
	ctx := context.Background()
	cut := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	hash := [32]byte{1}
	require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error {
		if err := tx.CreateSession(auth.Session{ID: "a", UserID: "u", AuthTime: cut.Add(-time.Hour), ExpiresAt: cut.Add(-time.Microsecond)}); err != nil {
			return err
		}
		return tx.AddToken(auth.RefreshToken{Hash: hash, SessionID: "a"})
	}))

	purge := make(chan error, 1)
	require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error {
		if _, _, err := tx.LockByToken(hash); err != nil {
			return err
		}
		go func() { purge <- s.Purge(ctx, cut) }()
		select {
		case err := <-purge:
			t.Fatalf("Purge did not wait for the locked token: %v", err)
		case <-time.After(500 * time.Millisecond):
		}
		return tx.Extend("a", cut.Add(time.Hour))
	}))
	require.NoError(t, <-purge)

	var sessions, tokens int64
	require.NoError(t, db.Model(&sessionRow{}).Count(&sessions).Error)
	require.NoError(t, db.Model(&tokenRow{}).Count(&tokens).Error)
	assert.EqualValues(t, 1, sessions)
	assert.EqualValues(t, 1, tokens)
}

// More expired sessions than one transaction of Purge takes.
func TestPurge_DeletesMoreThanOneBatch(t *testing.T) {
	s, db := open(t, "UTC")
	ctx := context.Background()
	cut := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error {
		for i := range 2500 {
			id := fmt.Sprintf("s%d", i)
			if err := tx.CreateSession(auth.Session{ID: id, UserID: "u", AuthTime: cut.Add(-2 * time.Hour), ExpiresAt: cut.Add(-time.Hour)}); err != nil {
				return err
			}
			if err := tx.AddToken(auth.RefreshToken{Hash: sha256.Sum256([]byte(id)), SessionID: id}); err != nil {
				return err
			}
		}
		return nil
	}))

	require.NoError(t, s.Purge(ctx, cut))

	var left int64
	require.NoError(t, db.Raw("SELECT (SELECT COUNT(*) FROM auth_sessions) + (SELECT COUNT(*) FROM auth_refresh_tokens)").Scan(&left).Error)
	assert.Zero(t, left)
}
