package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"time"
)

// reuseWindow is how long a used refresh token still gets a new one: the
// response was lost, or two tabs refresh at once. Later, a used token means
// that somebody copied it.
const reuseWindow = 10 * time.Second

// Tokens is what a client gets after a login or a refresh. ExpiresIn is the
// lifetime of the access token in seconds.
type Tokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int
}

// Kit is the issuing side: it starts sessions, rotates their refresh tokens and
// revokes them. spec/RefreshSession.tla checks its rules.
type Kit struct {
	*Verifier
	keys       *keys
	store      SessionStore
	sessionTTL time.Duration
	now        func() time.Time
}

// New reads auth.* from viper; signing_key and keys are required.
func New(store SessionStore) (*Kit, error) {
	c, err := loadConfig()
	if err != nil {
		return nil, err
	}
	ks, err := newKeys(c)
	if err != nil {
		return nil, err
	}
	v, err := NewVerifier()
	if err != nil {
		return nil, err
	}
	return &Kit{Verifier: v, keys: ks, store: store, sessionTTL: c.SessionTTL, now: time.Now}, nil
}

type LoginOption func(*Session)

// MFA records that the user has proven a second factor.
func MFA() LoginOption { return func(s *Session) { s.MFA = true } }

// Login starts a session for a user whom the service has authenticated.
func (k *Kit) Login(ctx context.Context, userID string, opts ...LoginOption) (Tokens, error) {
	if userID == "" {
		return Tokens{}, errors.New("auth: Login needs a user ID")
	}
	now := k.now()
	s := Session{ID: rand.Text(), UserID: userID, AuthTime: now, ExpiresAt: now.Add(k.sessionTTL)}
	for _, opt := range opts {
		opt(&s)
	}
	token, hash := newRefreshToken()
	err := k.store.Tx(ctx, func(tx SessionTx) error {
		if err := tx.CreateSession(s); err != nil {
			return err
		}
		return tx.AddToken(RefreshToken{Hash: hash, SessionID: s.ID})
	})
	if err != nil {
		return Tokens{}, err
	}
	return k.tokens(s, token, now)
}

// Refresh exchanges a refresh token for new tokens. Every token is good for one
// use and for retries within reuseWindow after it; used later, it revokes the
// session. Any token that is not accepted gets the same 401.
func (k *Kit) Refresh(ctx context.Context, token string) (Tokens, error) {
	// The window is judged by the time of arrival: a retry that came in time
	// must not become late, and end the session, by waiting for the lock.
	arrived := k.now()
	hash := sha256.Sum256([]byte(token))
	next, nextHash := newRefreshToken()
	var session *Session // set when the token is accepted
	err := k.store.Tx(ctx, func(tx SessionTx) error {
		s, t, err := tx.LockByToken(hash)
		if err != nil {
			return err
		}
		// A refusal returns nil: an error would roll back the Revoke below.
		if s == nil || s.RevokedAt != nil || !arrived.Before(s.ExpiresAt) {
			return nil
		}
		if t.UsedAt == nil {
			// The window starts now, not at arrival: the wait for the lock
			// must not use it up.
			if err := tx.MarkUsed(hash, k.now()); err != nil {
				return err
			}
		} else if arrived.After(t.UsedAt.Add(reuseWindow)) {
			return tx.Revoke(s.ID, k.now())
		}
		session = s
		return tx.AddToken(RefreshToken{Hash: nextHash, SessionID: s.ID})
	})
	if err != nil {
		return Tokens{}, err
	}
	if session == nil {
		return Tokens{}, errInvalidToken
	}
	// Signed as of arrival, so that no access token outlives a later revoke by
	// more than access_ttl.
	return k.tokens(*session, next, arrived)
}

// Revoke ends a session. The kit's Required and Optional refuse its access token at
// once; a service that only verifies accepts it until it expires. It does not stop
// when ctx ends: a client that hangs up must not keep its session alive.
func (k *Kit) Revoke(ctx context.Context, sessionID string) error {
	return k.store.Tx(context.WithoutCancel(ctx), func(tx SessionTx) error { return tx.Revoke(sessionID, k.now()) })
}

// RevokeUser ends all sessions of a user. After a password change, call it once
// the new password is stored: a login with the old one can start a session
// until then. Like Revoke it does not stop when ctx ends.
func (k *Kit) RevokeUser(ctx context.Context, userID string) error {
	return k.store.RevokeUser(context.WithoutCancel(ctx), userID, k.now())
}

func (k *Kit) tokens(s Session, refresh string, now time.Time) (Tokens, error) {
	access, err := k.keys.sign(Principal{UserID: s.UserID, SessionID: s.ID, MFA: s.MFA, AuthTime: s.AuthTime}, now)
	if err != nil {
		return Tokens{}, err
	}
	return Tokens{AccessToken: access, RefreshToken: refresh, ExpiresIn: int(k.keys.ttl.Seconds())}, nil
}

// newRefreshToken returns 256 random bits and the hash under which they are stored.
func newRefreshToken() (token string, hash [32]byte) {
	b := make([]byte, 32)
	rand.Read(b) // never fails: crypto/rand ends the program instead
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, sha256.Sum256([]byte(token))
}
