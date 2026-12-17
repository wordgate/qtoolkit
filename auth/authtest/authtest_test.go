package authtest_test

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/auth/authtest"
)

type store struct{ auth.SessionStore }

func (store) Tx(context.Context, func(auth.SessionTx) error) error { return nil }

// The kit, its tokens and its codes work with these settings alone, and go on
// working when the next test configures them again.
func TestConfigure(t *testing.T) {
	ctx := context.Background()
	authtest.Configure(t)
	kit, err := auth.New(store{})
	require.NoError(t, err)
	tokens, err := kit.Login(ctx, "u1")
	require.NoError(t, err)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer rdb.Close()
	codes, err := auth.NewCodes(rdb)
	require.NoError(t, err)
	code, err := codes.Issue(ctx, "ann", "192.0.2.1")
	require.NoError(t, err)

	authtest.Configure(t)
	kit, err = auth.New(store{})
	require.NoError(t, err)
	p, err := kit.Verify(ctx, tokens.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, "u1", p.UserID)
	codes, err = auth.NewCodes(rdb)
	require.NoError(t, err)
	assert.NoError(t, codes.Check(ctx, "ann", "192.0.2.1", code))
}
