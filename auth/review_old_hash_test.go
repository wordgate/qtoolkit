package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Security review: the old formats cannot tell some passwords with a NUL from the same
// password without it. HMAC, and so PBKDF2, fills its key up with zeros: "abc12" and
// "abc12\x00" are one key. bcrypt repeats the password and a NUL until it has 72 bytes:
// "abc12" and "abc12\x00abc12" are one key. argon2id tells them apart. Whoever knows the
// password signs in once with the other spelling: the kit stores an argon2id hash of
// that one, and from then on the user's own password is refused and only the other works.
// No code, no mail and no end of the sessions goes with that change. outdated keeps the
// same thing from happening with a bcrypt password of 72 bytes, but not here.
func TestReview_OldHashReplacedByAPasswordWithNUL(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, tc := range map[string]struct{ hash, typed string }{
			"pbkdf2": {pbkdf2Short, `abc12\u0000`},
			"bcrypt": {bcryptHash(t, "abc12"), `abc12\u0000abc12`},
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				l.account.PasswordHash = tc.hash
				// Refused or not, this must not change what the user's password does.
				other := l.post("/auth/login", `{"login":"ann@example.com","password":"`+tc.typed+`"}`)
				require.Contains(t, []int{200, 401, 422}, other.Code, other.Body.String())
				w := l.password("ann@example.com", "abc12")
				assert.Equal(t, 200, w.Code, "the user's own password, after a login with the other spelling answered %d", other.Code)
			})
		}
	})
}

// Security review: go-crypt compares as many bytes of the key as are stored. A PBKDF2
// hash that was cut off inside the key is not refused as unreadable, as a cut bcrypt hash
// is, but opens for other passwords: with two characters left, for one in 256. Then the
// kit stores the argon2id hash of the wrong password.
func TestReview_OldHashCutShortOpensForAWrongPassword(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.account.PasswordHash = pbkdf2Quick[:len(pbkdf2Quick)-41] // of "password"
		w := l.password("ann@example.com", "wrong-152")
		assert.Equal(t, 401, w.Code, "a wrong password")
	})
}

// Security review: redact replaces the secrets in the order it gets them, and
// replaceOldHash names the login before the hashes. A short login that occurs in a hash
// breaks it up, the whole hash is then not found, and salt and key reach the log.
func TestReview_OldHashInTheLogOfAShortLogin(t *testing.T) {
	const old = "$2y$05$DSkHxMldL1tIlfYmGAXkYOHitivMdDa6T1XLyPiBy1brYbE3fufLm" // of "correct horse"
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.account.Login, l.account.PasswordHash = "2y", old
		out := logs(t)
		l.storeFn = func(StorePassword) StorePassword {
			return func(_ context.Context, was Account, hash string) (bool, error) {
				return false, errors.New(fmt.Sprint("connection lost: ", was.PasswordHash))
			}
		}
		require.Equal(t, 200, l.password("ann@example.com", "correct horse").Code)
		require.Contains(t, out.String(), "connection lost")
		assert.NotContains(t, out.String(), old[7:], "salt and key of the stored hash")
	})
}
