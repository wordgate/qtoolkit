package auth

import (
	"context"
	"time"
)

type Session struct {
	ID, UserID          string
	MFA                 bool
	AuthTime, ExpiresAt time.Time
	RevokedAt           *time.Time
}

type RefreshToken struct {
	Hash      [32]byte
	SessionID string
	UsedAt    *time.Time
}

// SessionStore keeps sessions and the SHA-256 of their refresh tokens. It makes
// no decisions: rotation, reuse and revocation rules live in Kit. Times have at
// least microsecond precision and come back equal to what was stored. An error
// means the store failed; something that does not exist is a nil result.
type SessionStore interface {
	// Tx runs fn in one transaction: it commits when fn returns nil and rolls
	// back when fn returns an error, which Tx then returns.
	Tx(ctx context.Context, fn func(SessionTx) error) error
	// Session reads a session, revoked or not. (nil, nil) if there is none.
	Session(ctx context.Context, id string) (*Session, error)
	// RevokeUser revokes every session of the user that is not revoked yet. A
	// session revoked earlier keeps its time. It writes the same session rows
	// that LockByToken locks, so it waits for a refresh in progress and takes
	// effect after that one commits.
	RevokeUser(ctx context.Context, userID string, at time.Time) error
}

// SessionTx is the transaction handed to Tx. Methods act on the transaction's
// own view and take effect when Tx commits.
type SessionTx interface {
	CreateSession(Session) error
	// LockByToken locks the token row and then its session row, as the first
	// statements of the transaction, and returns both as of the lock, not as of
	// the start of the transaction. The locks last until the transaction ends:
	// another LockByToken on the same token or on a sibling token of the same
	// session waits, then reads what this transaction wrote. (nil, nil, nil) if
	// no token has this hash.
	//
	// A transaction writes only the token it locked and new tokens. Writing a
	// sibling token another transaction has locked would deadlock.
	LockByToken(hash [32]byte) (*Session, *RefreshToken, error)
	// MarkUsed sets UsedAt. It does not check whether the token was used.
	MarkUsed(hash [32]byte, at time.Time) error
	AddToken(RefreshToken) error
	// Revoke sets RevokedAt unless the session is revoked already; the first
	// time stays.
	Revoke(sessionID string, at time.Time) error
	// Extend moves ExpiresAt to until. It does nothing if the session is revoked,
	// is not there or already ends later: it never brings a session back and never
	// shortens one. Whether the session has expired is the caller's check.
	Extend(sessionID string, until time.Time) error
}
