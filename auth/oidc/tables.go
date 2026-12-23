package oidc

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"gorm.io/gorm"
)

// Identifier columns are varbinary, as in auth/gormstore: no collation may treat
// two of them as one. Codes, tokens and cookies are stored as their SHA-256 only.

// requestRow is one /authorize: what the program asked for, and what became of it.
type requestRow struct {
	ID            string     `gorm:"column:id;primaryKey;type:varbinary(32)"`
	ClientID      string     `gorm:"column:client_id;type:varbinary(128);not null"`
	Params        params     `gorm:"column:params;type:text;not null;serializer:json"`
	BrowserHash   []byte     `gorm:"column:browser_hash;type:binary(32);not null"`
	CreatedAt     time.Time  `gorm:"column:created_at;type:datetime(6);not null"`
	ExpiresAt     time.Time  `gorm:"column:expires_at;type:datetime(6);not null;index"`
	GrantID       *string    `gorm:"column:grant_id;type:varbinary(128)"`
	DeniedAt      *time.Time `gorm:"column:denied_at;type:datetime(6)"`
	CodeHash      []byte     `gorm:"column:code_hash;type:binary(32);uniqueIndex"`
	CodeExpiresAt *time.Time `gorm:"column:code_expires_at;type:datetime(6)"`
	CodeUsedAt    *time.Time `gorm:"column:code_used_at;type:datetime(6)"`
}

func (requestRow) TableName() string { return "oidc_requests" }

// params are the parameters of an authorization request that are needed later.
type params struct {
	RedirectURI string   `json:"redirect_uri"`
	State       string   `json:"state,omitempty"`
	Nonce       string   `json:"nonce,omitempty"`
	Scopes      []string `json:"scopes"` // granted
	Challenge   string   `json:"code_challenge,omitempty"`
	Silent      bool     `json:"silent,omitempty"`  // prompt=none
	MaxAge      *uint    `json:"max_age,omitempty"` // 0: sign in again
	LoginHint   string   `json:"login_hint,omitempty"`
	UserID      string   `json:"user_id,omitempty"` // of the id_token_hint
}

// grantRow is what a person gave a program. Its ID is the ID of a session in the
// auth.SessionStore, and the grant lives as long as that session.
type grantRow struct {
	ID        string    `gorm:"column:id;primaryKey;type:varbinary(128)"`
	UserID    string    `gorm:"column:user_id;type:varbinary(128);not null"`
	ClientID  string    `gorm:"column:client_id;type:varbinary(128);not null"`
	Scopes    []string  `gorm:"column:scopes;type:text;not null;serializer:json"`
	AMR       []string  `gorm:"column:amr;type:text;not null;serializer:json"`
	AuthTime  time.Time `gorm:"column:auth_time;type:datetime(6);not null"`
	ExpiresAt time.Time `gorm:"column:expires_at;type:datetime(6);not null;index"`
}

func (grantRow) TableName() string { return "oidc_grants" }

type refreshRow struct {
	TokenHash []byte     `gorm:"column:token_hash;primaryKey;type:binary(32)"`
	GrantID   string     `gorm:"column:grant_id;type:varbinary(128);not null;index"`
	UsedAt    *time.Time `gorm:"column:used_at;type:datetime(6)"`
}

func (refreshRow) TableName() string { return "oidc_refresh_tokens" }

type deviceRow struct {
	DeviceCodeHash []byte     `gorm:"column:device_code_hash;primaryKey;type:binary(32)"`
	UserCode       string     `gorm:"column:user_code;type:varbinary(16);not null;uniqueIndex"`
	ClientID       string     `gorm:"column:client_id;type:varbinary(128);not null"`
	Scopes         []string   `gorm:"column:scopes;type:text;not null;serializer:json"`
	CreatedAt      time.Time  `gorm:"column:created_at;type:datetime(6);not null"`
	ExpiresAt      time.Time  `gorm:"column:expires_at;type:datetime(6);not null;index"`
	State          string     `gorm:"column:state;type:varbinary(16);not null"`
	GrantID        *string    `gorm:"column:grant_id;type:varbinary(128)"`
	LastPolledAt   *time.Time `gorm:"column:last_polled_at;type:datetime(6)"`
}

func (deviceRow) TableName() string { return "oidc_device_codes" }

// Migrate creates or updates the tables oidc_requests, oidc_grants,
// oidc_refresh_tokens and oidc_device_codes.
func (p *Provider) Migrate() error {
	return p.db.AutoMigrate(&requestRow{}, &grantRow{}, &refreshRow{}, &deviceRow{})
}

// Purge deletes the authorization requests, device codes and grants that expired
// before the given time, and the refresh tokens of those grants. Run it from a job
// now and then, next to the Purge of the session store, with a time some days ago:
// a code that is used a second time ends its grant only while its request is there.
//
// It runs at READ COMMITTED, which locks no gaps, like the Purge of auth/gormstore.
// A refresh token that is stored meanwhile for a deleted grant stays behind, and is
// refused like any other of a grant that has ended.
//
// A refresh of a client with idle_ttl moves expires_at: it locks the grant and then
// its entry in the index. A delete by expires_at locks them the other way round, and
// also those of the first grant that has not ended, so the two would deadlock. The
// ended grants are therefore read without a lock and deleted by their ID.
func (p *Provider) Purge(ctx context.Context, before time.Time) error {
	db, readCommitted := p.db.WithContext(ctx), &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	var ended []string
	if err := db.Model(&grantRow{}).Where("expires_at < ?", before).Pluck("id", &ended).Error; err != nil {
		return err
	}
	for _, id := range ended {
		// Tokens first, as a refresh locks them.
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("grant_id = ?", id).Delete(&refreshRow{}).Error; err != nil {
				return err
			}
			done := tx.Where("id = ? AND expires_at < ?", id, before).Delete(&grantRow{})
			if done.Error == nil && done.RowsAffected == 0 {
				return errMoved
			}
			return done.Error
		}, readCommitted)
		if err != nil && !errors.Is(err, errMoved) {
			return err
		}
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, row := range []any{&requestRow{}, &deviceRow{}} {
			if err := tx.Where("expires_at < ?", before).Delete(row).Error; err != nil {
				return err
			}
		}
		return nil
	}, readCommitted)
}

// errMoved rolls back: a refresh has moved the end of the grant, which keeps its tokens.
var errMoved = errors.New("oidc: the grant has not ended")
