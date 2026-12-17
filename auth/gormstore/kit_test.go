package gormstore

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
	"gorm.io/gorm"
)

// countingStore counts how often a refresh took the first-use branch.
type countingStore struct {
	*Store
	marked atomic.Int32
}

type countingTx struct {
	auth.SessionTx
	marked *atomic.Int32
}

func (s *countingStore) Tx(ctx context.Context, fn func(auth.SessionTx) error) error {
	return s.Store.Tx(ctx, func(tx auth.SessionTx) error { return fn(countingTx{tx, &s.marked}) })
}

func (t countingTx) MarkUsed(hash [32]byte, at time.Time) error {
	t.marked.Add(1)
	return t.SessionTx.MarkUsed(hash, at)
}

func newKit(t *testing.T) (*auth.Kit, *countingStore, *gorm.DB) {
	t.Helper()
	s, db := open(t, "UTC")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("auth.issuer", "https://accounts.example.com")
	viper.Set("auth.audience", "example")
	viper.Set("auth.signing_key", "k1")
	viper.Set("auth.keys", []map[string]any{{"kid": "k1",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}})
	store := &countingStore{Store: s}
	k, err := auth.New(store)
	require.NoError(t, err)
	return k, store, db
}

// 20 requests with one token at once: all get a working token, one of them by
// the first use.
func TestKit_OneFirstUse(t *testing.T) {
	k, store, _ := newKit(t)
	ctx := context.Background()
	first, err := k.Login(ctx, "u1")
	require.NoError(t, err)

	got := make([]auth.Tokens, 20)
	errs := make([]error, len(got))
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = k.Refresh(ctx, first.RefreshToken)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, store.marked.Load())
	for _, tokens := range got {
		_, err := k.Refresh(ctx, tokens.RefreshToken)
		require.NoError(t, err)
	}
}

// The refusal of a late reuse is an error for the caller, but the revoke that
// comes with it must be committed.
func TestKit_LateReuseRevokes(t *testing.T) {
	k, store, db := newKit(t)
	ctx := context.Background()
	first, err := k.Login(ctx, "u1")
	require.NoError(t, err)
	second, err := k.Refresh(ctx, first.RefreshToken)
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE auth_refresh_tokens SET used_at = used_at - INTERVAL 11 SECOND WHERE used_at IS NOT NULL").Error)

	_, err = k.Refresh(ctx, first.RefreshToken)
	assert.Error(t, err)
	p, err := k.Verify(ctx, first.AccessToken)
	require.NoError(t, err)
	s, err := store.Session(ctx, p.SessionID)
	require.NoError(t, err)
	assert.NotNil(t, s.RevokedAt)
	_, err = k.Refresh(ctx, second.RefreshToken)
	assert.Error(t, err)
}

// Requests refresh in a chain while the user is revoked: whatever they hold
// afterwards is refused.
func TestKit_NoTokenAfterRevoke(t *testing.T) {
	k, _, _ := newKit(t)
	ctx := context.Background()
	for round := 0; round < 10; round++ {
		first, err := k.Login(ctx, "u1")
		require.NoError(t, err)
		last := make([]string, 8)
		var wg sync.WaitGroup
		for i := range last {
			wg.Add(1)
			go func() {
				defer wg.Done()
				last[i] = first.RefreshToken
				for {
					next, err := k.Refresh(ctx, last[i])
					if err != nil {
						return
					}
					last[i] = next.RefreshToken
				}
			}()
		}
		time.Sleep(20 * time.Millisecond)
		require.NoError(t, k.RevokeUser(ctx, "u1"))
		wg.Wait() // ends only because the revoke stops every chain
		for _, token := range append(last, first.RefreshToken) {
			_, err := k.Refresh(ctx, token)
			assert.Error(t, err)
		}
	}
}
