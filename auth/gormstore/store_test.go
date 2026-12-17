package gormstore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/auth/storetest"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var packageDir, _ = os.Getwd()

var testDB struct {
	sync.Once
	cfg *driver.Config
	err error
}

// open returns an empty store on a MariaDB database of this package. loc is the
// time zone of the DSN: the stored times must come back equal in any of them.
func open(t *testing.T, loc string) (*Store, *gorm.DB) {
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

	cfg := testDB.cfg.Clone()
	l, err := time.LoadLocation(loc)
	require.NoError(t, err)
	cfg.Loc, cfg.ParseTime = l, true
	db, err := gorm.Open(mysql.Open(cfg.FormatDSN()), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	t.Cleanup(func() {
		if pool, err := db.DB(); err == nil {
			pool.Close()
		}
	})
	s := New(db)
	require.NoError(t, s.Migrate())
	require.NoError(t, db.Exec("DELETE FROM auth_refresh_tokens").Error)
	require.NoError(t, db.Exec("DELETE FROM auth_sessions").Error)
	return s, db
}

func TestStore_Contract(t *testing.T) {
	for _, loc := range []string{"UTC", "Asia/Tokyo", "America/Los_Angeles"} {
		t.Run(loc, func(t *testing.T) {
			storetest.Run(t, func(t *testing.T) auth.SessionStore {
				s, _ := open(t, loc)
				return s
			})
		})
	}
}

func TestMigrate_IsRepeatableAndHoldsOnlyHashes(t *testing.T) {
	s, db := open(t, "UTC")
	require.NoError(t, s.Migrate())

	type col struct{ Table, Name, Type string }
	var cols []col
	require.NoError(t, db.Raw(`SELECT TABLE_NAME AS "table", COLUMN_NAME AS name, COLUMN_TYPE AS type
		FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN ('auth_sessions','auth_refresh_tokens')`).Scan(&cols).Error)
	var got []string
	for _, c := range cols {
		got = append(got, c.Table+"."+c.Name+":"+c.Type)
	}
	sort.Strings(got)
	assert.Equal(t, []string{
		"auth_refresh_tokens.session_id:varbinary(128)",
		"auth_refresh_tokens.token_hash:binary(32)",
		"auth_refresh_tokens.used_at:datetime(6)",
		"auth_sessions.auth_time:datetime(6)",
		"auth_sessions.expires_at:datetime(6)",
		"auth_sessions.id:varbinary(128)",
		"auth_sessions.mfa:tinyint(1)",
		"auth_sessions.revoked_at:datetime(6)",
		"auth_sessions.user_id:varbinary(128)",
	}, got)
}

func TestPurge_DeletesOnlySessionsExpiredBeforeWithTheirTokens(t *testing.T) {
	s, db := open(t, "Asia/Tokyo")
	ctx := context.Background()
	cut := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	mk := func(id string, expires time.Time, revoked bool) {
		require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error {
			if err := tx.CreateSession(auth.Session{ID: id, UserID: "u", AuthTime: cut.Add(-100 * time.Hour), ExpiresAt: expires}); err != nil {
				return err
			}
			if err := tx.AddToken(auth.RefreshToken{Hash: sha256.Sum256([]byte(id)), SessionID: id}); err != nil {
				return err
			}
			if revoked {
				return tx.Revoke(id, cut.Add(-time.Hour))
			}
			return nil
		}))
	}
	mk("old", cut.Add(-time.Microsecond), false)
	mk("old-revoked", cut.Add(-48*time.Hour), true)
	mk("edge", cut, false)
	mk("live", cut.Add(time.Hour), false)
	mk("live-revoked", cut.Add(time.Hour), true) // revoked but not expired: kept

	require.NoError(t, s.Purge(ctx, cut))

	var sessions, tokens []string
	require.NoError(t, db.Raw("SELECT id FROM auth_sessions ORDER BY id").Scan(&sessions).Error)
	require.NoError(t, db.Raw("SELECT session_id FROM auth_refresh_tokens ORDER BY session_id").Scan(&tokens).Error)
	assert.Equal(t, []string{"edge", "live", "live-revoked"}, sessions)
	assert.Equal(t, []string{"edge", "live", "live-revoked"}, tokens)
}
