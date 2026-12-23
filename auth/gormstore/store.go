// Package gormstore is the MariaDB/MySQL auth.SessionStore, on GORM.
//
//	store := gormstore.New(db)
//	if err := store.Migrate(); err != nil { ... }
//	kit, err := auth.New(store)
//
// Use a DSN with loc=UTC. Times are stored as datetime(6) in the DSN's zone; in
// a zone with daylight saving time, an instant in the hour that is repeated
// when the clocks go back cannot be told apart from its twin.
//
// Run Purge from a job now and then: sessions are never deleted otherwise.
package gormstore

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/wordgate/qtoolkit/auth"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Identifier columns are varbinary: no collation may treat "user", "USER", "üser"
// and "user " as one.
type sessionRow struct {
	ID        string     `gorm:"column:id;primaryKey;type:varbinary(128)"`
	UserID    string     `gorm:"column:user_id;type:varbinary(128);not null;index"`
	MFA       bool       `gorm:"column:mfa;not null"`
	AuthTime  time.Time  `gorm:"column:auth_time;type:datetime(6);not null"`
	ExpiresAt time.Time  `gorm:"column:expires_at;type:datetime(6);not null;index"`
	RevokedAt *time.Time `gorm:"column:revoked_at;type:datetime(6)"`
}

func (sessionRow) TableName() string { return "auth_sessions" }

type tokenRow struct {
	TokenHash []byte     `gorm:"column:token_hash;primaryKey;type:binary(32)"`
	SessionID string     `gorm:"column:session_id;type:varbinary(128);not null;index"`
	UsedAt    *time.Time `gorm:"column:used_at;type:datetime(6)"`
}

func (tokenRow) TableName() string { return "auth_refresh_tokens" }

type Store struct{ db *gorm.DB }

func New(db *gorm.DB) *Store { return &Store{db} }

// Migrate creates or updates the tables auth_sessions and auth_refresh_tokens.
func (s *Store) Migrate() error { return s.db.AutoMigrate(&sessionRow{}, &tokenRow{}) }

// purgeBatch bounds one transaction of Purge, and the parameters of its statements.
const purgeBatch = 1000

// Purge deletes the sessions that expired before the given time, with their
// tokens. Sessions that are revoked but not yet expired stay: they are what
// tells a stolen token from an unknown one.
//
// It locks rows in the order of a refresh: the tokens, then the sessions by
// their primary key. It reads the index on expires_at without locks, because
// Extend holds a session row while it moves the entry there; a delete that
// searches that index deadlocks with it.
//
// It runs at READ COMMITTED, which locks no gaps. With the default isolation it
// locks the places where a refresh stores its next token, also for live
// sessions next to a deleted one, and the refresh fails with a deadlock.
// A token that a refresh stores meanwhile for a deleted session may stay
// behind; LockByToken treats it as unknown. The server's binlog_format must not
// be STATEMENT, which refuses writes at this isolation level.
func (s *Store) Purge(ctx context.Context, before time.Time) error {
	for {
		var ids [][]byte
		err := s.db.WithContext(ctx).Model(&sessionRow{}).Where("expires_at < ?", before).Limit(purgeBatch).Pluck("id", &ids).Error
		if err != nil || len(ids) == 0 {
			return err
		}
		if err := s.purge(ctx, ids, before); err != nil {
			return err
		}
	}
}

// purge deletes those of the sessions that are still expired once their tokens
// and rows are locked: a refresh it waited for may have extended one.
func (s *Store) purge(ctx context.Context, ids [][]byte, before time.Time) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT token_hash FROM auth_refresh_tokens WHERE session_id IN ? FOR UPDATE", ids).Error; err != nil {
			return err
		}
		var expired [][]byte
		if err := tx.Raw("SELECT id FROM auth_sessions FORCE INDEX (PRIMARY) WHERE id IN ? AND expires_at < ? FOR UPDATE", ids, before).
			Scan(&expired).Error; err != nil || len(expired) == 0 {
			return err
		}
		if err := tx.Where("session_id IN ?", expired).Delete(&tokenRow{}).Error; err != nil {
			return err
		}
		return tx.Where("id IN ?", expired).Delete(&sessionRow{}).Error
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

func (s *Store) Tx(ctx context.Context, fn func(auth.SessionTx) error) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return fn(&storeTx{tx}) })
}

func (s *Store) Session(ctx context.Context, id string) (*auth.Session, error) {
	var r sessionRow
	err := s.db.WithContext(ctx).Where("id = ?", id).Take(&r).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.session(), nil
}

const (
	revokeTries = 5
	errDeadlock = 1213 // ER_LOCK_DEADLOCK
)

// RevokeUser updates the user's sessions that are not revoked yet. The update
// takes the same row locks as LockByToken, so it waits for a transaction that
// holds a session.
//
// It can deadlock with Purge, which locks a session row before its entry in the
// index on user_id. The database then rolls the whole update back and no session
// is revoked, so a deadlock is tried again. After an error the sessions live on.
func (s *Store) RevokeUser(ctx context.Context, userID string, at time.Time) error {
	for try := 1; ; try++ {
		err := s.db.WithContext(ctx).Model(&sessionRow{}).
			Where("user_id = ? AND revoked_at IS NULL", userID).Update("revoked_at", at.UTC()).Error
		var e *mysql.MySQLError
		if !errors.As(err, &e) || e.Number != errDeadlock || try == revokeTries || ctx.Err() != nil {
			return err
		}
	}
}

type storeTx struct{ tx *gorm.DB }

func (t *storeTx) CreateSession(s auth.Session) error {
	return t.tx.Create(&sessionRow{
		ID: s.ID, UserID: s.UserID, MFA: s.MFA,
		AuthTime: s.AuthTime.UTC(), ExpiresAt: s.ExpiresAt.UTC(), RevokedAt: utc(s.RevokedAt),
	}).Error
}

// LockByToken runs two SELECT ... FOR UPDATE, token row first and session row
// second, as the first statements of the transaction. A locking read returns
// the latest committed row, not the snapshot of the transaction's first read.
// A refresh writes only its own token, so two requests on one session queue on
// the session row instead of deadlocking. Purge takes the rows in this order too.
func (t *storeTx) LockByToken(hash [32]byte) (*auth.Session, *auth.RefreshToken, error) {
	var r tokenRow
	err := t.tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("token_hash = ?", hash[:]).Take(&r).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var s sessionRow
	// A token without its session cannot be used: treat it as unknown.
	err = t.tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", r.SessionID).Take(&s).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return s.session(), r.token(), nil
}

func (t *storeTx) MarkUsed(hash [32]byte, at time.Time) error {
	return t.tx.Model(&tokenRow{}).Where("token_hash = ?", hash[:]).Update("used_at", at.UTC()).Error
}

func (t *storeTx) AddToken(r auth.RefreshToken) error {
	return t.tx.Create(&tokenRow{TokenHash: r.Hash[:], SessionID: r.SessionID, UsedAt: utc(r.UsedAt)}).Error
}

func (t *storeTx) Revoke(sessionID string, at time.Time) error {
	return t.tx.Model(&sessionRow{}).Where("id = ? AND revoked_at IS NULL", sessionID).Update("revoked_at", at.UTC()).Error
}

func (t *storeTx) Extend(sessionID string, until time.Time) error {
	return t.tx.Model(&sessionRow{}).Where("id = ? AND revoked_at IS NULL AND expires_at < ?", sessionID, until.UTC()).
		Update("expires_at", until.UTC()).Error
}

func (r sessionRow) session() *auth.Session {
	return &auth.Session{ID: r.ID, UserID: r.UserID, MFA: r.MFA,
		AuthTime: r.AuthTime.UTC(), ExpiresAt: r.ExpiresAt.UTC(), RevokedAt: utc(r.RevokedAt)}
}

func (r tokenRow) token() *auth.RefreshToken {
	t := &auth.RefreshToken{SessionID: r.SessionID, UsedAt: utc(r.UsedAt)}
	copy(t.Hash[:], r.TokenHash)
	return t
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
