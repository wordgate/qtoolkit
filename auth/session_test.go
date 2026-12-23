package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memStore is a SessionStore in memory, with one lock for all transactions. The
// same rules on a real database: gormstore/kit_test.go.
type memStore struct {
	mu       sync.Mutex
	sessions map[string]Session
	tokens   map[[32]byte]RefreshToken

	marked     int    // MarkUsed calls
	commitErr  error  // Tx rolls back and returns this
	beforeLock func() // runs in Tx before LockByToken returns
}

func newMemStore() *memStore {
	return &memStore{sessions: map[string]Session{}, tokens: map[[32]byte]RefreshToken{}}
}

func clone[K comparable, V any](m map[K]V) map[K]V {
	c := make(map[K]V, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func (s *memStore) Tx(_ context.Context, fn func(SessionTx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sessions, tokens := clone(s.sessions), clone(s.tokens)
	err := fn((*memTx)(s))
	if err == nil {
		err = s.commitErr
	}
	if err != nil {
		s.sessions, s.tokens = sessions, tokens
	}
	return err
}

func (s *memStore) Session(_ context.Context, id string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[id]; ok {
		return &sess, nil
	}
	return nil, nil
}

func (s *memStore) RevokeUser(_ context.Context, userID string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sess := range s.sessions {
		if sess.UserID == userID {
			_ = (*memTx)(s).Revoke(id, at)
		}
	}
	return nil
}

type memTx memStore

func (t *memTx) CreateSession(s Session) error { t.sessions[s.ID] = s; return nil }

func (t *memTx) LockByToken(hash [32]byte) (*Session, *RefreshToken, error) {
	if t.beforeLock != nil {
		t.beforeLock()
	}
	tok, ok := t.tokens[hash]
	if !ok {
		return nil, nil, nil
	}
	sess := t.sessions[tok.SessionID]
	return &sess, &tok, nil
}

func (t *memTx) MarkUsed(hash [32]byte, at time.Time) error {
	t.marked++
	tok := t.tokens[hash]
	tok.UsedAt = &at
	t.tokens[hash] = tok
	return nil
}

func (t *memTx) AddToken(tok RefreshToken) error { t.tokens[tok.Hash] = tok; return nil }

func (t *memTx) Revoke(id string, at time.Time) error {
	if sess, ok := t.sessions[id]; ok && sess.RevokedAt == nil {
		sess.RevokedAt = &at
		t.sessions[id] = sess
	}
	return nil
}

func (t *memTx) Extend(id string, until time.Time) error {
	if sess, ok := t.sessions[id]; ok && sess.RevokedAt == nil && sess.ExpiresAt.Before(until) {
		sess.ExpiresAt = until
		t.sessions[id] = sess
	}
	return nil
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newKit has an hour of session, so that a test need not cross 30 days, and a
// clock that starts at the real time: the Verifier has no other.
func newKit(t *testing.T) (*Kit, *memStore, *testClock) {
	t.Helper()
	cfg := issuerConfig(t, "k1", keySpec{"k1", newECKey(t)})
	cfg["session_ttl"] = "1h"
	setConfig(t, cfg)
	store := newMemStore()
	k, err := New(store)
	require.NoError(t, err)
	clock := &testClock{t: time.Now()}
	k.now = clock.now
	return k, store, clock
}

func login(t *testing.T, k *Kit, opts ...LoginOption) (Tokens, Principal) {
	t.Helper()
	tokens, err := k.Login(context.Background(), "u1", opts...)
	require.NoError(t, err)
	p, err := k.Verify(context.Background(), tokens.AccessToken)
	require.NoError(t, err)
	return tokens, p
}

func refresh(t *testing.T, k *Kit, token string) Tokens {
	t.Helper()
	tokens, err := k.Refresh(context.Background(), token)
	require.NoError(t, err)
	return tokens
}

func refuses(t *testing.T, k *Kit, token string) {
	t.Helper()
	tokens, err := k.Refresh(context.Background(), token)
	assert.Equal(t, errInvalidToken, err)
	assert.Zero(t, tokens)
}

func revoked(t *testing.T, k *Kit, id string) bool {
	t.Helper()
	s, err := k.store.Session(context.Background(), id)
	require.NoError(t, err)
	return s.RevokedAt != nil
}

func TestNew_NeedsSigningKey(t *testing.T) {
	setConfig(t, map[string]any{"issuer": "https://a.example.com", "audience": "x", "jwks_url": "https://a.example.com/jwks"})
	_, err := New(newMemStore())
	assert.ErrorContains(t, err, "auth.signing_key")
}

func TestLogin(t *testing.T) {
	k, store, clock := newKit(t)
	tokens, p := login(t, k)
	assert.Equal(t, "u1", p.UserID)
	assert.False(t, p.MFA)
	assert.Equal(t, clock.now().Unix(), p.AuthTime.Unix())
	assert.Equal(t, 600, tokens.ExpiresIn)

	s := store.sessions[p.SessionID]
	assert.Equal(t, "u1", s.UserID)
	assert.Equal(t, time.Hour, s.ExpiresAt.Sub(clock.now()))

	other, q := login(t, k, MFA())
	assert.True(t, q.MFA)
	assert.NotEqual(t, p.SessionID, q.SessionID)
	assert.NotEqual(t, tokens.RefreshToken, other.RefreshToken)
}

func TestLogin_EmptyUserID(t *testing.T) {
	k, store, _ := newKit(t)
	_, err := k.Login(context.Background(), "")
	assert.Error(t, err)
	assert.Empty(t, store.sessions)
}

// The session keeps who, when and how: a refresh is not a login.
func TestRefresh_KeepsPrincipal(t *testing.T) {
	k, _, clock := newKit(t)
	tokens, p := login(t, k, MFA())
	clock.add(5 * time.Minute)
	next := refresh(t, k, tokens.RefreshToken)
	assert.NotEqual(t, tokens.RefreshToken, next.RefreshToken)
	assert.Equal(t, 600, next.ExpiresIn)
	q, err := k.Verify(context.Background(), next.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, p, q)
}

func TestRefresh_NoTokenAfterRevoke(t *testing.T) {
	k, _, clock := newKit(t)
	first, p := login(t, k)
	second := refresh(t, k, first.RefreshToken)
	require.NoError(t, k.Revoke(context.Background(), p.SessionID))
	refuses(t, k, second.RefreshToken) // never used
	refuses(t, k, first.RefreshToken)  // used, inside the window
	clock.add(time.Minute)
	refuses(t, k, first.RefreshToken) // used, after the window
}

func TestRefresh_LateReuseRevokes(t *testing.T) {
	k, _, clock := newKit(t)
	first, p := login(t, k)
	second := refresh(t, k, first.RefreshToken)
	clock.add(reuseWindow + time.Millisecond)
	refuses(t, k, first.RefreshToken)
	assert.True(t, revoked(t, k, p.SessionID), "the revoke was not committed")
	refuses(t, k, second.RefreshToken)
}

// Every retry gets a token, but none of them prolongs the window.
func TestRefresh_WindowDoesNotSlide(t *testing.T) {
	k, _, clock := newKit(t)
	first, p := login(t, k)
	refresh(t, k, first.RefreshToken)
	clock.add(reuseWindow - time.Second)
	refresh(t, k, first.RefreshToken)
	clock.add(2 * time.Second)
	refuses(t, k, first.RefreshToken)
	assert.True(t, revoked(t, k, p.SessionID))
}

func TestRefresh_RetryInWindowSucceeds(t *testing.T) {
	k, _, clock := newKit(t)
	first, p := login(t, k)
	clock.add(20 * time.Minute)       // the window starts at the first use, not at the login
	refresh(t, k, first.RefreshToken) // the response is lost
	clock.add(reuseWindow)
	second := refresh(t, k, first.RefreshToken)
	clock.add(time.Minute)
	refresh(t, k, second.RefreshToken)
	assert.False(t, revoked(t, k, p.SessionID))
}

// A retry that arrived in time does not become late by waiting for the lock,
// and the window of a first use that waited starts when it got the lock.
func TestRefresh_WaitingForLockIsNotLate(t *testing.T) {
	k, store, clock := newKit(t)
	first, p := login(t, k)

	store.beforeLock = func() { clock.add(reuseWindow + time.Second) }
	refresh(t, k, first.RefreshToken)
	store.beforeLock = nil
	refresh(t, k, first.RefreshToken)

	store.beforeLock = func() { clock.add(reuseWindow + time.Second) }
	refresh(t, k, first.RefreshToken)
	assert.False(t, revoked(t, k, p.SessionID))
}

// The wait for the lock must not prolong the access token: a revoke that comes
// right after the commit leaves it at most access_ttl.
func TestRefresh_AccessTokenCountsFromArrival(t *testing.T) {
	k, store, clock := newKit(t)
	first, _ := login(t, k)
	arrived := clock.now()
	store.beforeLock = func() { clock.add(time.Minute) }
	next := refresh(t, k, first.RefreshToken)
	payload, err := base64Dec(strings.Split(next.AccessToken, ".")[1])
	require.NoError(t, err)
	var c struct{ Exp int64 }
	require.NoError(t, json.Unmarshal(payload, &c))
	assert.Equal(t, arrived.Add(10*time.Minute).Unix(), c.Exp)
}

func TestRefresh_OneFirstUse(t *testing.T) {
	k, store, _ := newKit(t)
	first, p := login(t, k)
	var wg sync.WaitGroup
	got := make([]Tokens, 20)
	errs := make([]error, len(got))
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = k.Refresh(context.Background(), first.RefreshToken)
		}()
	}
	wg.Wait()
	distinct := map[string]bool{}
	for i := range got {
		require.NoError(t, errs[i])
		distinct[got[i].RefreshToken] = true
	}
	assert.Len(t, distinct, len(got))
	assert.Equal(t, 1, store.marked)
	assert.False(t, revoked(t, k, p.SessionID))
}

func TestRefresh_ExpiredSession(t *testing.T) {
	k, _, clock := newKit(t)
	first, p := login(t, k)
	clock.add(time.Hour - time.Second)
	second := refresh(t, k, first.RefreshToken)
	clock.add(time.Second) // a refresh does not prolong the session
	refuses(t, k, second.RefreshToken)
	refuses(t, k, first.RefreshToken)
	assert.False(t, revoked(t, k, p.SessionID))
}

func TestRefresh_UnknownToken(t *testing.T) {
	k, _, _ := newKit(t)
	login(t, k)
	for _, token := range []string{"", "x", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		refuses(t, k, token)
	}
}

// A transaction that fails is neither a 401, which would sign the user out, nor
// a token that the store does not have.
func TestRefresh_StoreFails(t *testing.T) {
	k, store, _ := newKit(t)
	first, _ := login(t, k)
	boom := errors.New("boom")
	store.commitErr = boom
	tokens, err := k.Refresh(context.Background(), first.RefreshToken)
	assert.ErrorIs(t, err, boom)
	assert.Zero(t, tokens)
	_, err = k.Login(context.Background(), "u1")
	assert.ErrorIs(t, err, boom)
	store.commitErr = nil
	refresh(t, k, first.RefreshToken)
}

func TestRevokeUser_AllSessions(t *testing.T) {
	k, _, _ := newKit(t)
	a, _ := login(t, k)
	b, _ := login(t, k)
	other, err := k.Login(context.Background(), "u2")
	require.NoError(t, err)
	require.NoError(t, k.RevokeUser(context.Background(), "u1"))
	refuses(t, k, a.RefreshToken)
	refuses(t, k, b.RefreshToken)
	refresh(t, k, other.RefreshToken)
}

func TestStore_HoldsNoPlainToken(t *testing.T) {
	k, store, _ := newKit(t)
	first, _ := login(t, k)
	second := refresh(t, k, first.RefreshToken)
	require.Len(t, store.tokens, 2)
	dump := []byte(fmt.Sprintf("%+v", store.sessions))
	for hash, tok := range store.tokens {
		dump = append(dump, hash[:]...)
		dump = append(dump, fmt.Sprintf("%+v %s", tok, tok.Hash[:])...)
	}
	for _, plain := range []string{first.RefreshToken, second.RefreshToken} {
		assert.Len(t, plain, 43) // 256 bits
		raw, err := base64Dec(plain)
		require.NoError(t, err)
		assert.False(t, bytes.Contains(dump, []byte(plain)))
		assert.False(t, bytes.Contains(dump, raw))
	}
}
