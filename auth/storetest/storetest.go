// Package storetest is the contract every auth.SessionStore must pass.
//
//	func TestStore(t *testing.T) {
//		storetest.Run(t, func(t *testing.T) auth.SessionStore { return newStore(t) })
//	}
//
// open must return a store with no sessions in it.
package storetest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
)

const wait = 20 * time.Second

var seq atomic.Int64

func id(prefix string) string { return fmt.Sprintf("%s-%d", prefix, seq.Add(1)) }

func hash(s string) [32]byte { return sha256.Sum256([]byte(s)) }

// at is a time with microseconds, the finest the store has to keep.
func at(sec int) time.Time { return time.Date(2026, 12, 17, 10, 0, sec, 123456000, time.UTC) }

func session(user string) auth.Session {
	return auth.Session{ID: id("s"), UserID: user, MFA: true, AuthTime: at(1), ExpiresAt: at(1).Add(720 * time.Hour)}
}

func within(t *testing.T, what string, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish in %s", what, d)
	}
}

// seed stores a session with the given unused tokens.
func seed(t *testing.T, s auth.SessionStore, sess auth.Session, tokens ...string) {
	t.Helper()
	require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error {
		if err := tx.CreateSession(sess); err != nil {
			return err
		}
		for _, tok := range tokens {
			if err := tx.AddToken(auth.RefreshToken{Hash: hash(tok), SessionID: sess.ID}); err != nil {
				return err
			}
		}
		return nil
	}))
}

func lock(t *testing.T, s auth.SessionStore, tok string) (*auth.Session, *auth.RefreshToken) {
	t.Helper()
	var sess *auth.Session
	var rt *auth.RefreshToken
	require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error {
		var err error
		sess, rt, err = tx.LockByToken(hash(tok))
		return err
	}))
	return sess, rt
}

// Run runs the contract.
func Run(t *testing.T, open func(t *testing.T) auth.SessionStore) {
	cases := map[string]func(*testing.T, auth.SessionStore){
		"RoundTrip":                   roundTrip,
		"UnknownIsNil":                unknownIsNil,
		"MarkUsedAndRevoke":           markUsedAndRevoke,
		"RollbackOnError":             rollbackOnError,
		"CommitOnNilAfterRevoke":      commitOnNilAfterRevoke,
		"LockByTokenWaitsForSession":  lockWaits,
		"SameTokenSeesUsedAt":         sameTokenSeesUsedAt,
		"OneFirstUse":                 oneFirstUse,
		"LockByTokenReadsLatest":      lockReadsLatest,
		"RevokeUser":                  revokeUser,
		"RevokeUserWaitsForTx":        revokeUserWaits,
		"IdentifiersMatchExactly":     identifiersMatchExactly,
		"RevokeUserKeepsOriginalTime": revokeUserKeepsTime,
		"NoDeadlockOnTwoRefreshes":    noDeadlock,
		"ManySiblingsAreAllFindable":  siblings,
		"Extend":                      extend,
		"ExtendWithRevokeUser":        extendWithRevokeUser,
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) { f(t, open(t)) })
	}
}

func roundTrip(t *testing.T, s auth.SessionStore) {
	ctx := context.Background()
	want := session("u1")
	seed(t, s, want, "tok")

	got, err := s.Session(ctx, want.ID)
	require.NoError(t, err)
	assert.Equal(t, want.ID, got.ID)
	assert.Equal(t, want.UserID, got.UserID)
	assert.True(t, got.MFA)
	assert.True(t, want.AuthTime.Equal(got.AuthTime), "%v != %v", want.AuthTime, got.AuthTime)
	assert.True(t, want.ExpiresAt.Equal(got.ExpiresAt), "%v != %v", want.ExpiresAt, got.ExpiresAt)
	assert.Nil(t, got.RevokedAt)

	sess, rt := lock(t, s, "tok")
	assert.Equal(t, want.ID, sess.ID)
	assert.Equal(t, hash("tok"), rt.Hash)
	assert.Equal(t, want.ID, rt.SessionID)
	assert.Nil(t, rt.UsedAt)

	plain := want
	plain.ID, plain.MFA = id("s"), false
	seed(t, s, plain)
	got, err = s.Session(ctx, plain.ID)
	require.NoError(t, err)
	assert.False(t, got.MFA)
}

func unknownIsNil(t *testing.T, s auth.SessionStore) {
	got, err := s.Session(context.Background(), "nope")
	require.NoError(t, err)
	assert.Nil(t, got)

	require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error {
		sess, rt, err := tx.LockByToken(hash("unknown"))
		assert.Nil(t, sess)
		assert.Nil(t, rt)
		return err
	}))
}

func markUsedAndRevoke(t *testing.T, s auth.SessionStore) {
	sess := session("u1")
	seed(t, s, sess, "a")
	require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error {
		if err := tx.MarkUsed(hash("a"), at(5)); err != nil {
			return err
		}
		if err := tx.AddToken(auth.RefreshToken{Hash: hash("b"), SessionID: sess.ID}); err != nil {
			return err
		}
		return tx.Revoke(sess.ID, at(6))
	}))
	got, rt := lock(t, s, "a")
	require.NotNil(t, rt.UsedAt)
	assert.True(t, at(5).Equal(*rt.UsedAt), "%v", rt.UsedAt)
	require.NotNil(t, got.RevokedAt)
	assert.True(t, at(6).Equal(*got.RevokedAt))
	_, rb := lock(t, s, "b")
	assert.Nil(t, rb.UsedAt)

	// the first revoke time stays
	require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error { return tx.Revoke(sess.ID, at(30)) }))
	got, _ = lock(t, s, "a")
	assert.True(t, at(6).Equal(*got.RevokedAt))
}

var errBoom = errors.New("boom")

func rollbackOnError(t *testing.T, s auth.SessionStore) {
	ctx := context.Background()
	existing := session("u1")
	seed(t, s, existing, "a")
	created := session("u1")

	err := s.Tx(ctx, func(tx auth.SessionTx) error {
		require.NoError(t, tx.CreateSession(created))
		require.NoError(t, tx.AddToken(auth.RefreshToken{Hash: hash("new"), SessionID: created.ID}))
		require.NoError(t, tx.MarkUsed(hash("a"), at(5)))
		require.NoError(t, tx.Revoke(existing.ID, at(6)))
		return errBoom
	})
	assert.ErrorIs(t, err, errBoom)

	gone, err := s.Session(ctx, created.ID)
	require.NoError(t, err)
	assert.Nil(t, gone)
	got, rt := lock(t, s, "a")
	assert.Nil(t, rt.UsedAt)
	assert.Nil(t, got.RevokedAt)
	sess, rt := lock(t, s, "new")
	assert.Nil(t, sess)
	assert.Nil(t, rt)
}

// Kit carries the outcome of a refresh out of Tx and returns nil, so that a
// revoke after token reuse is committed.
func commitOnNilAfterRevoke(t *testing.T, s auth.SessionStore) {
	sess := session("u1")
	seed(t, s, sess, "a")
	outcome := ""
	require.NoError(t, s.Tx(context.Background(), func(tx auth.SessionTx) error {
		if err := tx.Revoke(sess.ID, at(7)); err != nil {
			return err
		}
		outcome = "reuse"
		return nil
	}))
	assert.Equal(t, "reuse", outcome)
	got, err := s.Session(context.Background(), sess.ID)
	require.NoError(t, err)
	require.NotNil(t, got.RevokedAt)
	assert.True(t, at(7).Equal(*got.RevokedAt))
}

// Two tokens of one session: the second transaction waits for the first to
// commit, then reads what the first wrote.
func lockWaits(t *testing.T, s auth.SessionStore) {
	sess := session("u1")
	seed(t, s, sess, "a", "b")
	ctx := context.Background()

	holding := make(chan struct{})
	release := make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- s.Tx(ctx, func(tx auth.SessionTx) error {
			if _, _, err := tx.LockByToken(hash("a")); err != nil {
				return err
			}
			close(holding)
			<-release
			if err := tx.MarkUsed(hash("a"), at(9)); err != nil {
				return err
			}
			return tx.Revoke(sess.ID, at(8))
		})
	}()
	<-holding

	var secondSession *auth.Session
	var secondToken *auth.RefreshToken
	var returned atomic.Bool
	second := make(chan error, 1)
	go func() {
		second <- s.Tx(ctx, func(tx auth.SessionTx) error {
			var err error
			secondSession, secondToken, err = tx.LockByToken(hash("b"))
			returned.Store(true)
			return err
		})
	}()

	time.Sleep(500 * time.Millisecond)
	assert.False(t, returned.Load(), "LockByToken returned while another transaction holds the session")
	close(release)

	for _, ch := range []chan error{first, second} {
		select {
		case err := <-ch:
			require.NoError(t, err)
		case <-time.After(wait):
			t.Fatal("transaction did not finish")
		}
	}
	require.NotNil(t, secondSession.RevokedAt)
	assert.True(t, at(8).Equal(*secondSession.RevokedAt))
	assert.Nil(t, secondToken.UsedAt) // b itself was not used
}

// The same token twice: the second reads the UsedAt the first wrote.
func sameTokenSeesUsedAt(t *testing.T, s auth.SessionStore) {
	sess := session("u1")
	seed(t, s, sess, "a")
	ctx := context.Background()
	holding, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- s.Tx(ctx, func(tx auth.SessionTx) error {
			if _, _, err := tx.LockByToken(hash("a")); err != nil {
				return err
			}
			close(holding)
			<-release
			return tx.MarkUsed(hash("a"), at(9))
		})
	}()
	<-holding
	var seen *auth.RefreshToken
	second := make(chan error, 1)
	go func() {
		second <- s.Tx(ctx, func(tx auth.SessionTx) error {
			var err error
			_, seen, err = tx.LockByToken(hash("a"))
			return err
		})
	}()
	time.Sleep(300 * time.Millisecond)
	close(release)
	for _, ch := range []chan error{first, second} {
		select {
		case err := <-ch:
			require.NoError(t, err)
		case <-time.After(wait):
			t.Fatal("transaction did not finish")
		}
	}
	require.NotNil(t, seen.UsedAt)
	assert.True(t, at(9).Equal(*seen.UsedAt))
}

// Of many requests with one token, exactly one finds it unused.
func oneFirstUse(t *testing.T, s auth.SessionStore) {
	for round := 0; round < 5; round++ {
		sess := session("u1")
		tok := id("tok")
		seed(t, s, sess, tok)
		var first atomic.Int32
		var wg sync.WaitGroup
		errs := make([]error, 20)
		within(t, "concurrent first uses", wait, func() {
			for i := range errs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = s.Tx(context.Background(), func(tx auth.SessionTx) error {
						_, rt, err := tx.LockByToken(hash(tok))
						if err != nil {
							return err
						}
						if rt.UsedAt == nil {
							first.Add(1)
							return tx.MarkUsed(hash(tok), at(15))
						}
						return nil
					})
				}()
			}
			wg.Wait()
		})
		for _, err := range errs {
			require.NoError(t, err)
		}
		assert.EqualValues(t, 1, first.Load())
	}
}

// A transaction that has read before another commits still reads the
// committed state after it takes the lock (no stale snapshot).
func lockReadsLatest(t *testing.T, s auth.SessionStore) {
	sess := session("u1")
	other := session("u2")
	seed(t, s, sess, "a")
	seed(t, s, other, "o")
	ctx := context.Background()

	started := make(chan struct{})
	proceed := make(chan struct{})
	result := make(chan *auth.Session, 1)
	errc := make(chan error, 1)
	go func() {
		errc <- s.Tx(ctx, func(tx auth.SessionTx) error {
			// First read of the transaction: starts its snapshot.
			if _, _, err := tx.LockByToken(hash("o")); err != nil {
				return err
			}
			close(started)
			<-proceed
			got, _, err := tx.LockByToken(hash("a"))
			result <- got
			return err
		})
	}()
	<-started
	require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error { return tx.Revoke(sess.ID, at(10)) }))
	close(proceed)
	require.NoError(t, <-errc)
	got := <-result
	require.NotNil(t, got.RevokedAt, "the lock read a stale snapshot")
}

func revokeUser(t *testing.T, s auth.SessionStore) {
	ctx := context.Background()
	a, b, c := session("victim"), session("victim"), session("bystander")
	seed(t, s, a, "a")
	seed(t, s, b, "b")
	seed(t, s, c, "c")
	require.NoError(t, s.RevokeUser(ctx, "victim", at(11)))
	for _, tc := range []struct {
		id      string
		revoked bool
	}{{a.ID, true}, {b.ID, true}, {c.ID, false}} {
		got, err := s.Session(ctx, tc.id)
		require.NoError(t, err)
		if tc.revoked {
			require.NotNil(t, got.RevokedAt, tc.id)
			assert.True(t, at(11).Equal(*got.RevokedAt))
		} else {
			assert.Nil(t, got.RevokedAt, tc.id)
		}
	}
	// a refresh after the commit sees the revocation
	sess, _ := lock(t, s, "a")
	require.NotNil(t, sess.RevokedAt)
	assert.True(t, at(11).Equal(*sess.RevokedAt))
	// no sessions at all is not an error
	require.NoError(t, s.RevokeUser(ctx, "nobody", at(11)))
}

func revokeUserKeepsTime(t *testing.T, s auth.SessionStore) {
	ctx := context.Background()
	a, b := session("u1"), session("u1")
	seed(t, s, a, "a")
	seed(t, s, b, "b")
	require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error { return tx.Revoke(a.ID, at(12)) }))
	require.NoError(t, s.RevokeUser(ctx, "u1", at(40)))
	got, err := s.Session(ctx, a.ID)
	require.NoError(t, err)
	assert.True(t, at(12).Equal(*got.RevokedAt), "an earlier revoke time was overwritten: %v", got.RevokedAt)
	got, err = s.Session(ctx, b.ID)
	require.NoError(t, err)
	assert.True(t, at(40).Equal(*got.RevokedAt))
}

// RevokeUser waits for a transaction that holds the session; a LockByToken
// after its commit sees the revocation.
func revokeUserWaits(t *testing.T, s auth.SessionStore) {
	sess := session("u1")
	seed(t, s, sess, "a")
	ctx := context.Background()

	holding := make(chan struct{})
	release := make(chan struct{})
	txDone := make(chan error, 1)
	go func() {
		txDone <- s.Tx(ctx, func(tx auth.SessionTx) error {
			if _, _, err := tx.LockByToken(hash("a")); err != nil {
				return err
			}
			close(holding)
			<-release
			return tx.MarkUsed(hash("a"), at(13))
		})
	}()
	<-holding
	var revoked atomic.Bool
	revDone := make(chan error, 1)
	go func() {
		err := s.RevokeUser(ctx, "u1", at(14))
		revoked.Store(true)
		revDone <- err
	}()
	time.Sleep(500 * time.Millisecond)
	assert.False(t, revoked.Load(), "RevokeUser did not wait for the transaction holding the session")
	close(release)
	for _, ch := range []chan error{txDone, revDone} {
		select {
		case err := <-ch:
			require.NoError(t, err)
		case <-time.After(wait):
			t.Fatal("did not finish")
		}
	}
	got, rt := lock(t, s, "a")
	require.NotNil(t, got.RevokedAt)
	assert.True(t, at(14).Equal(*got.RevokedAt))
	require.NotNil(t, rt.UsedAt)
	assert.True(t, at(13).Equal(*rt.UsedAt))
}

// Two requests refresh one session at once: both finish, neither is a victim of
// a deadlock, whichever token each holds.
func noDeadlock(t *testing.T, s auth.SessionStore) {
	for round := 0; round < 10; round++ {
		sess := session("u1")
		a, b := id("ta"), id("tb")
		seed(t, s, sess, a, b)
		var wg sync.WaitGroup
		errs := make([]error, 4)
		toks := []string{a, b, a, b}
		within(t, "concurrent refreshes", wait, func() {
			for i, tok := range toks {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = s.Tx(context.Background(), func(tx auth.SessionTx) error {
						_, rt, err := tx.LockByToken(hash(tok))
						if err != nil {
							return err
						}
						if rt.UsedAt != nil {
							return tx.Revoke(sess.ID, at(20))
						}
						if err := tx.MarkUsed(hash(tok), at(15)); err != nil {
							return err
						}
						return tx.AddToken(auth.RefreshToken{Hash: hash(id("n")), SessionID: sess.ID})
					})
				}()
			}
			wg.Wait()
		})
		for _, err := range errs {
			require.NoError(t, err)
		}
	}
}

func siblings(t *testing.T, s auth.SessionStore) {
	sess := session("u1")
	toks := []string{"a", "b", "c", "d"}
	seed(t, s, sess, toks...)
	for _, tok := range toks {
		got, rt := lock(t, s, tok)
		assert.Equal(t, sess.ID, got.ID)
		assert.Equal(t, hash(tok), rt.Hash)
	}
}

// "user", "USER", "üser" and "user " are four users: no collation may fold them.
func identifiersMatchExactly(t *testing.T, s auth.SessionStore) {
	ctx := context.Background()
	users := []string{"user", "USER", "üser", "user "}
	sessions := map[string]auth.Session{}
	for i, u := range users {
		sess := session(u)
		sess.ID = fmt.Sprintf("Sess-%d", i)
		sessions[u] = sess
		seed(t, s, sess, fmt.Sprintf("tok-%d", i))
	}
	require.NoError(t, s.RevokeUser(ctx, "user", at(11)))
	for _, u := range users {
		got, err := s.Session(ctx, sessions[u].ID)
		require.NoError(t, err)
		require.NotNil(t, got, u)
		if u == "user" {
			assert.NotNil(t, got.RevokedAt)
		} else {
			assert.Nil(t, got.RevokedAt, "RevokeUser(\"user\") revoked the session of %q", u)
		}
	}
	for _, other := range []string{"sess-0", "SESS-0", "Sess-0 "} {
		got, err := s.Session(ctx, other)
		require.NoError(t, err)
		assert.Nil(t, got, "Session(%q) found another session", other)
	}
}

func extend(t *testing.T, s auth.SessionStore) {
	ctx := context.Background()
	move := func(id string, until time.Time) {
		t.Helper()
		require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error { return tx.Extend(id, until) }))
	}
	read := func(id string) auth.Session {
		t.Helper()
		got, err := s.Session(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, got)
		return *got
	}
	sess, other := session("u1"), session("u1")
	seed(t, s, sess, "a")
	seed(t, s, other, "b")
	later := sess.ExpiresAt.Add(365 * 24 * time.Hour)

	move(sess.ID, later)
	want := sess
	want.ExpiresAt = later
	assert.Equal(t, want, read(sess.ID), "nothing but the end changes")
	assert.Equal(t, other, read(other.ID), "another session of the user stays")

	move(sess.ID, later.Add(-time.Hour))
	assert.True(t, later.Equal(read(sess.ID).ExpiresAt), "it is never shortened")

	require.NoError(t, s.RevokeUser(ctx, "u1", at(7)))
	move(sess.ID, later.Add(time.Hour))
	got := read(sess.ID)
	assert.True(t, later.Equal(got.ExpiresAt), "a revoked session is not extended")
	require.NotNil(t, got.RevokedAt)
	assert.True(t, at(7).Equal(*got.RevokedAt))

	move(id("nobody"), later)
}

// Extends of one user's sessions run while RevokeUser ends them, some of them
// behind a LockByToken as in a refresh: nobody fails, and once RevokeUser has
// committed no session is alive and no end moves any more.
func extendWithRevokeUser(t *testing.T, s auth.SessionStore) {
	ctx := context.Background()
	for round := 0; round < 3; round++ {
		user := id("u")
		var sessions []auth.Session
		var toks []string
		for range 4 {
			sess, tok := session(user), id("tok")
			seed(t, s, sess, tok)
			sessions, toks = append(sessions, sess), append(toks, tok)
		}
		// Every Extend asks for a later end than any before it.
		var step atomic.Int64
		next := func() time.Time {
			return sessions[0].ExpiresAt.Add(time.Duration(step.Add(1)) * time.Second)
		}
		read := func() (out []auth.Session) {
			for _, sess := range sessions {
				got, err := s.Session(ctx, sess.ID)
				require.NoError(t, err)
				require.NotNil(t, got)
				out = append(out, *got)
			}
			return out
		}

		var stop atomic.Bool
		var wg sync.WaitGroup
		errs := make([]error, 16)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sess, tok := sessions[i%len(sessions)], toks[i%len(toks)]
				for errs[i] == nil && !stop.Load() {
					errs[i] = s.Tx(ctx, func(tx auth.SessionTx) error {
						if i >= len(errs)/2 {
							if _, _, err := tx.LockByToken(hash(tok)); err != nil {
								return err
							}
						}
						return tx.Extend(sess.ID, next())
					})
				}
			}()
		}
		time.Sleep(200 * time.Millisecond)
		revoked := make([]error, 3)
		within(t, "RevokeUser against Extend", wait, func() {
			var rw sync.WaitGroup
			for i := range revoked {
				rw.Add(1)
				go func() {
					defer rw.Done()
					revoked[i] = s.RevokeUser(ctx, user, at(14))
				}()
			}
			rw.Wait()
		})
		committed := read()
		time.Sleep(100 * time.Millisecond)
		stop.Store(true)
		within(t, "concurrent extends", wait, wg.Wait)
		for _, err := range append(errs, revoked...) {
			require.NoError(t, err)
		}
		require.NoError(t, s.Tx(ctx, func(tx auth.SessionTx) error { return tx.Extend(sessions[0].ID, next()) }))

		for i, got := range read() {
			require.NotNil(t, got.RevokedAt, got.ID)
			assert.True(t, at(14).Equal(*got.RevokedAt))
			assert.True(t, got.ExpiresAt.After(sessions[i].ExpiresAt), "no Extend ran before RevokeUser")
			assert.True(t, committed[i].ExpiresAt.Equal(got.ExpiresAt), "extended after RevokeUser committed: %v, then %v", committed[i].ExpiresAt, got.ExpiresAt)
		}
	}
}
