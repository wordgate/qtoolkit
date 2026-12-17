package totp_test

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	otptotp "github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth/totp"
)

// The two functions below are the pattern the README asks services to follow:
// a check is only a success when a conditional UPDATE changed one row, so two
// requests carrying the same code cannot both pass.

// useCode checks a TOTP code and records its step.
func useCode(ctx context.Context, db *sql.DB, userID, code string, now time.Time) (bool, error) {
	var secret string
	var last int64
	err := db.QueryRowContext(ctx, `SELECT secret, last_step FROM totp_example_users WHERE id = ?`, userID).Scan(&secret, &last)
	if err != nil {
		return false, err
	}
	step, ok := totp.Verify(secret, code, last, now)
	if !ok {
		return false, nil
	}
	res, err := db.ExecContext(ctx, `UPDATE totp_example_users SET last_step = ? WHERE id = ? AND last_step < ?`, step, userID, step)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// useRecovery consumes a recovery code.
func useRecovery(ctx context.Context, db *sql.DB, userID, code string) (bool, error) {
	h := totp.HashRecovery(code)
	res, err := db.ExecContext(ctx, `UPDATE totp_example_recovery SET used_at = UTC_TIMESTAMP() WHERE user_id = ? AND hash = ? AND used_at IS NULL`, userID, h[:])
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		if os.Getenv("CI") == "true" {
			t.Fatal("QTOOLKIT_TEST_DSN is not set")
		}
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	// Count matched rows, not changed rows: a check that forgot its condition
	// then reports every request as a success instead of hiding behind
	// "the value did not change". The conditional UPDATE is right either way.
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	cfg.ClientFoundRows = true
	conn, err := mysql.NewConnector(cfg)
	require.NoError(t, err)
	db := sql.OpenDB(conn)
	db.SetMaxOpenConns(50)
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP TABLE IF EXISTS totp_example_users, totp_example_recovery`)
		db.Close()
	})
	for _, q := range []string{
		`DROP TABLE IF EXISTS totp_example_users, totp_example_recovery`,
		`CREATE TABLE totp_example_users (id VARCHAR(36) PRIMARY KEY, secret VARCHAR(64) NOT NULL, last_step BIGINT NOT NULL DEFAULT 0)`,
		`CREATE TABLE totp_example_recovery (hash BINARY(32) PRIMARY KEY, user_id VARCHAR(36) NOT NULL, used_at DATETIME NULL)`,
	} {
		_, err := db.Exec(q)
		require.NoError(t, err, q)
	}
	return db
}

// race runs fn in n goroutines released together and counts the true results.
func race(t *testing.T, n int, fn func() (bool, error)) int {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	var mu sync.Mutex
	won := 0
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := fn()
			assert.NoError(t, err)
			if ok {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	return won
}

func TestExample_ConcurrentCodeSucceedsOnce(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	secret, _, err := totp.New("Example", "ann@example.com")
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO totp_example_users (id, secret) VALUES ('u1', ?)`, secret)
	require.NoError(t, err)

	now := time.Now()
	code := codeNow(t, secret, now)
	assert.Equal(t, 1, race(t, 30, func() (bool, error) { return useCode(ctx, db, "u1", code, now) }))

	ok, err := useCode(ctx, db, "u1", code, now)
	require.NoError(t, err)
	assert.False(t, ok, "and not afterwards either")

	// the next step's code still works: the replay guard is per step
	ok, err = useCode(ctx, db, "u1", codeNow(t, secret, now.Add(30*time.Second)), now)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestExample_ConcurrentRecoveryCodeSucceedsOnce(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	plain, hashes, err := totp.RecoveryCodes()
	require.NoError(t, err)
	for _, h := range hashes {
		_, err := db.Exec(`INSERT INTO totp_example_recovery (hash, user_id) VALUES (?, 'u1')`, h[:])
		require.NoError(t, err)
	}

	assert.Equal(t, 1, race(t, 30, func() (bool, error) { return useRecovery(ctx, db, "u1", plain[0]) }))

	ok, err := useRecovery(ctx, db, "u1", plain[0])
	require.NoError(t, err)
	assert.False(t, ok)

	// another code, typed in lower case without dashes, and another user's claim on it
	ok, err = useRecovery(ctx, db, "u2", plain[1])
	require.NoError(t, err)
	assert.False(t, ok, "a code belongs to its user")
	ok, err = useRecovery(ctx, db, "u1", lowerNoDashes(plain[1]))
	require.NoError(t, err)
	assert.True(t, ok)
}

func codeNow(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	c, err := otptotp.GenerateCode(secret, at)
	require.NoError(t, err)
	return c
}

func lowerNoDashes(s string) string { return strings.ToLower(strings.ReplaceAll(s, "-", "")) }
