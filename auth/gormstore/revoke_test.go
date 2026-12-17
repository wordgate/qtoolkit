package gormstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
	"gorm.io/gorm"
)

// Purge locks a session row and then its entry in the index on user_id,
// RevokeUser the other way round. Somebody holds the row of the expired session
// until both are waiting: Purge for the row, RevokeUser behind it with the
// index entry. MariaDB then rolls RevokeUser back, with all sessions of the user.
func TestRevokeUser_DeadlockWithPurge(t *testing.T) {
	s, db := open(t, "UTC")
	ctx := context.Background()
	cut := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error {
		for i := range 50 { // others, so that the index on user_id is worth using
			id := fmt.Sprintf("x%d", i)
			if err := tx.CreateSession(auth.Session{ID: id, UserID: id, AuthTime: cut, ExpiresAt: cut.Add(time.Hour)}); err != nil {
				return err
			}
		}
		for id, expires := range map[string]time.Time{"a-expired": cut.Add(-time.Second), "b": cut.Add(time.Hour), "c": cut.Add(time.Hour)} {
			if err := tx.CreateSession(auth.Session{ID: id, UserID: "u", AuthTime: cut.Add(-time.Hour), ExpiresAt: expires}); err != nil {
				return err
			}
		}
		return nil
	}))

	hold := db.Begin()
	defer hold.Rollback()
	require.NoError(t, hold.Exec("SELECT * FROM auth_sessions WHERE id = 'a-expired' FOR UPDATE").Error)
	purge, revoke := make(chan error, 1), make(chan error, 1)
	go func() { purge <- s.Purge(ctx, cut) }()
	time.Sleep(300 * time.Millisecond)
	go func() { revoke <- s.RevokeUser(ctx, "u", cut) }()
	time.Sleep(300 * time.Millisecond)
	require.NoError(t, hold.Commit().Error)
	assert.NoError(t, <-purge)
	assert.NoError(t, <-revoke)

	var alive, revoked []string
	require.NoError(t, db.Raw("SELECT id FROM auth_sessions WHERE user_id = 'u' AND revoked_at IS NULL").Scan(&alive).Error)
	assert.Empty(t, alive, "sessions of the user that are still alive")
	require.NoError(t, db.Raw("SELECT id FROM auth_sessions WHERE revoked_at IS NOT NULL ORDER BY id").Scan(&revoked).Error)
	assert.Equal(t, []string{"b", "c"}, revoked)
}

// The database is made to fail every UPDATE by a GORM callback.
func TestRevokeUser_RetriesOnlyDeadlocks(t *testing.T) {
	for _, tt := range []struct {
		name   string
		code   uint16
		cancel bool
		tries  int
	}{
		{"deadlock every time", 1213, false, revokeTries},
		{"deadlock, caller gone", 1213, true, 1},
		{"lock wait timeout", 1205, false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, db := open(t, "UTC")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tries := 0
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("fail", func(tx *gorm.DB) {
				tries++
				if tt.cancel {
					cancel()
				}
				_ = tx.AddError(&mysql.MySQLError{Number: tt.code})
			}))
			// By its text: GORM drops the type when the rollback fails too, as it
			// may once ctx is done.
			require.ErrorContains(t, s.RevokeUser(ctx, "u", time.Now()), fmt.Sprintf("Error %d", tt.code))
			assert.Equal(t, tt.tries, tries)
		})
	}
}
