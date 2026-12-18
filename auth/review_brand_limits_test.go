package auth

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Security review: Codes has WithPrefix, Limiter has nothing like it, so two brands on
// one redis share the password counters of an address. Whoever has registered the
// victim's address at brand b, with a password of their own, signs in there after every
// nine guesses at brand a: that clears the counter, and the limit of ten is gone.
func TestReview_ALoginAtOneBrandClearsTheLimitOfAnother(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		a := newLoginEnv(t, e)
		kit, _, _, r := httpKit(t, nil)
		require.NoError(t, r.SetTrustedProxies(nil))
		hash, err := HashPassword("the attacker's")
		require.NoError(t, err)
		r.POST("/auth/login", kit.PasswordLogin(NewLimiter(e.rdb).WithPrefix("brand-b:"), func(context.Context, Identity) (*Account, error) {
			return &Account{ID: "99", Identity: Identity{Email, a.email}, PasswordHash: hash}, nil
		}, nil))
		b := &loginEnv{r: r, ip: a.ip, local: a.local, email: a.email}

		guesses := 0
		for i := range 3 * limitAccountIP {
			if a.password("ann@example.com", "a wrong one").Code == 401 {
				guesses++
			}
			if i%9 == 8 {
				require.Equal(t, 200, b.password("ann@example.com", "the attacker's").Code)
			}
		}
		assert.Equal(t, limitAccountIP, guesses, "guesses at brand a from one address")
	})
}
