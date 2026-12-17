package auth

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Security review: PasswordLogin reads the hash, then spends tens of milliseconds on
// argon2, then starts the session. A password change that stores the new hash and
// calls RevokeUser in between, in the order the README asks for, ends the sessions
// that exist: the one of the old password starts right after and lives on.
func TestReview_OldPasswordLoginSurvivesAPasswordChange(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		newHash, err := HashPassword("the new one")
		require.NoError(t, err)
		orig := comparePasswordAndHash
		t.Cleanup(func() { comparePasswordAndHash = orig })
		var change sync.Once
		comparePasswordAndHash = func(pw, hash string) (bool, error) {
			change.Do(func() { // changePassword of the README, in another request
				l.account.PasswordHash = newHash
				require.NoError(t, l.kit.RevokeUser(context.Background(), l.account.ID))
			})
			return orig(pw, hash)
		}
		w := l.password("ann@example.com", "the right one")
		require.Equal(t, 401, l.password("ann@example.com", "the right one").Code, "the old password is gone")
		var out struct {
			Data struct {
				Access string `json:"access_token"`
			}
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		live := req{method: "GET", path: "/live", header: map[string]string{"Authorization": "Bearer " + out.Data.Access}}.do(l.r)
		assert.Equal(t, 401, live.Code, "RequireLive, with a session of the old password, after the change")
	})
}
