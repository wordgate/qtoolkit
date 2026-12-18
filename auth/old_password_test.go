package auth

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

var shippedRefusalTime = refusalTime

// The tests of the limits are refused hundreds of times.
func TestMain(m *testing.M) {
	refusalTime = 0
	os.Exit(m.Run())
}

func bcryptHash(t *testing.T, pw string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	require.NoError(t, err)
	return string(h)
}

// Hashes of "the right one", "abc12" and "password" that other programs made: Python's
// hashlib with the parameters of go-crypt's pbkdf2.NewSHA256, and passlib's manual.
const (
	pbkdf2Right = "$pbkdf2-sha256$310000$....................AQ$o9qd9ugoUy6Di/i11Gcw2RHw6zaev5il3yNBsWiZNSM"
	pbkdf2Short = "$pbkdf2-sha256$310000$AAECAwQFBgcICQoLDA0ODw$qG66f/rBNm5tqAj1KhIXgHUm.1.IiIvkwTIhQxObRqA"
	pbkdf2Quick = "$pbkdf2-sha256$6400$0ZrzXitFSGltTQnBWOsdAw$Y11AchqV4b0sUisdZd0Xr97KWoymNE0LNNrnEgY4H9M"
)

func TestCheckPassword_OldFormats(t *testing.T) {
	for name, tc := range map[string]struct{ pw, hash string }{
		"bcrypt $2y$, htpasswd": {"correct horse", "$2y$05$DSkHxMldL1tIlfYmGAXkYOHitivMdDa6T1XLyPiBy1brYbE3fufLm"},
		"bcrypt $2a$":           {"correct horse", bcryptHash(t, "correct horse")},
		"bcrypt $2b$":           {"correct horse", strings.Replace(bcryptHash(t, "correct horse"), "$2a$", "$2b$", 1)},
		"pbkdf2, 6400 rounds":   {"password", pbkdf2Quick},
		"pbkdf2, 310000 rounds": {"abc12", pbkdf2Short},
	} {
		t.Run(name, func(t *testing.T) {
			ok, err := CheckPassword(tc.pw, tc.hash)
			require.NoError(t, err)
			assert.True(t, ok)
			ok, err = CheckPassword(tc.pw+"x", tc.hash)
			require.NoError(t, err)
			assert.False(t, ok)
		})
	}
}

// A hash with a known beginning and nothing readable after it is an error, not a wrong
// password, and never a match.
func TestCheckPassword_BrokenOldHash(t *testing.T) {
	for _, hash := range []string{
		"$2a$10$short",
		"$2a$99$" + strings.Repeat("a", 53),
		"$pbkdf2-sha256$",
		strings.Replace(pbkdf2Quick, "$6400$", "$x$", 1),
		"$pbkdf2-sha256$6400$0ZrzXitFSGltTQnBWOsdAw$",
	} {
		ok, err := CheckPassword("whatever1", hash)
		assert.Error(t, err, hash)
		assert.False(t, ok, hash)
	}
}

// The formats take different times, bcrypt and PBKDF2 more than twice as long as
// argon2id: every refusal waits for the same moment.
func TestCheckPassword_RefusalsTakeTheSameTime(t *testing.T) {
	refusalTime = shippedRefusalTime
	t.Cleanup(func() { refusalTime = 0 })
	argon, err := HashPassword("correct horse")
	require.NoError(t, err)
	for name, hash := range map[string]string{
		"no account": "", "argon2id": argon, "bcrypt": bcryptHash(t, "correct horse"), "pbkdf2": pbkdf2Quick, "unreadable": unreadableHash,
	} {
		start := time.Now()
		ok, _ := CheckPassword("battery staple", hash)
		assert.False(t, ok)
		assert.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond, name)
	}
}

// hash is what the account has stored now.
func (l *loginEnv) hash() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.account.PasswordHash
}

func assertNewFormat(t *testing.T, pw, hash string) {
	t.Helper()
	assert.True(t, strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$"), hash)
	ok, err := CheckPassword(pw, hash)
	assert.NoError(t, err)
	assert.True(t, ok, "the new hash is of the same password")
}

func TestPasswordLogin_OldHashIsReplaced(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, tc := range map[string]struct{ pw, hash string }{
			"bcrypt":                    {"the right one", bcryptHash(t, "the right one")},
			"bcrypt, 71 bytes":          {strings.Repeat("a", 71), bcryptHash(t, strings.Repeat("a", 71))},
			"bcrypt, 5 characters":      {"abc12", bcryptHash(t, "abc12")},
			"pbkdf2, more than 8 chars": {"the right one", pbkdf2Right},
			"pbkdf2, 5 characters":      {"abc12", pbkdf2Short},
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				l.account.PasswordHash = tc.hash
				assert.Equal(t, 401, l.password("ann@example.com", tc.pw+"x").Code)
				assert.Equal(t, tc.hash, l.hash(), "a wrong password replaces nothing")

				w := l.password("ann@example.com", tc.pw)
				assert.Equal(t, 200, w.Code, w.Body.String())
				replaced := l.hash()
				assertNewFormat(t, tc.pw, replaced)

				assert.Equal(t, 200, l.password("ann@example.com", tc.pw).Code)
				assert.Equal(t, replaced, l.hash(), "replaced once")
				assert.Equal(t, 401, l.password("ann@example.com", tc.pw+"x").Code)
			})
		}
	})
}

// bcrypt reads 72 bytes and ignores the rest. What was typed may then be another
// password than the user's, and its hash would lock the user out.
func TestPasswordLogin_BcryptCannotTellALongPassword(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		first72 := strings.Repeat("a", 72)
		old := bcryptHash(t, first72) // also what a program that cuts stores for first72 + "the rest"
		for _, typed := range []string{first72, first72 + "the rset"} {
			l := newLoginEnv(t, e)
			l.account.PasswordHash = old
			assert.Equal(t, 200, l.password("ann@example.com", typed).Code)
			assert.Equal(t, old, l.hash())
			assert.Equal(t, 200, l.password("ann@example.com", first72+"the rest").Code)
		}
	})
}

// Whatever happens to the write, the login succeeds, and a later one tries again.
func TestPasswordLogin_ReplacingFailsButTheLoginDoesNot(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		old := bcryptHash(t, "the right one")
		for name, stores := range map[string]bool{"nothing stored": false, "stored, but the answer was lost": true} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				l.account.PasswordHash = old
				out := logs(t)
				tried := "no attempt"
				l.storeFn = func(next StorePassword) StorePassword {
					return func(ctx context.Context, was Account, hash string) (bool, error) {
						tried = hash
						if stores {
							_, _ = next(ctx, was, hash)
						}
						return false, fmt.Errorf("connection lost: %s %s %s", was.Login, was.PasswordHash, hash)
					}
				}
				w := l.password("ann@example.com", "the right one")
				assert.Equal(t, 200, w.Code, w.Body.String())
				assert.Equal(t, 1, l.live())
				assert.Contains(t, out.String(), "connection lost")
				assert.Contains(t, out.String(), "account=7")
				for _, secret := range []string{l.email, old, tried, "the right one"} {
					assert.NotContains(t, out.String(), secret)
				}

				l.storeFn = nil
				assert.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
				assertNewFormat(t, "the right one", l.hash())
			})
		}
	})
}

// Two devices of one user: while one login runs, the other replaces the hash. That is
// no change of the password.
func TestPasswordLogin_ReplacedByAnotherLoginMeanwhile(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.account.PasswordHash = bcryptHash(t, "the right one")
		l.second = func() (*Account, error) { // the session exists, the account is read again
			assert.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
			a := l.account
			return &a, nil
		}
		w := l.password("ann@example.com", "the right one")
		assert.Equal(t, 200, w.Code, w.Body.String())
		assert.Equal(t, 2, l.live())
		assertNewFormat(t, "the right one", l.hash())
	})
}

func TestPasswordLogin_OldHashManyAtOnce(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.account.PasswordHash = bcryptHash(t, "the right one")
		answers := make([]*httptest.ResponseRecorder, 6)
		var wg sync.WaitGroup
		for i := range answers {
			wg.Go(func() { answers[i] = l.password("ann@example.com", "the right one") })
		}
		wg.Wait()
		for _, w := range answers {
			assert.Equal(t, 200, w.Code, w.Body.String())
		}
		assertNewFormat(t, "the right one", l.hash())
	})
}

// The password changes while a login with the old one runs on an old hash. The new
// password stays, and no session of the old one is left.
func TestPasswordLogin_OldHashAndAChangeMeanwhile(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		newHash, err := HashPassword("the new one")
		require.NoError(t, err)
		change := func(t *testing.T, l *loginEnv) { // changePassword of the README
			l.mu.Lock()
			l.account.PasswordHash = newHash
			l.mu.Unlock()
			require.NoError(t, l.kit.RevokeUser(context.Background(), l.account.ID))
		}
		t.Run("before the second look", func(t *testing.T) {
			l := newLoginEnv(t, e)
			l.account.PasswordHash = bcryptHash(t, "the right one")
			l.second = func() (*Account, error) {
				change(t, l)
				a := l.account
				return &a, nil
			}
			w := l.password("ann@example.com", "the right one")
			assert.Equal(t, 401, w.Code, w.Body.String())
			assert.Equal(t, 0, l.live())
			assert.Equal(t, newHash, l.hash())
		})
		t.Run("before the write", func(t *testing.T) {
			l := newLoginEnv(t, e)
			l.account.PasswordHash = bcryptHash(t, "the right one")
			wrote := false
			l.storeFn = func(next StorePassword) StorePassword {
				return func(ctx context.Context, was Account, hash string) (bool, error) {
					wrote = true
					change(t, l)
					return next(ctx, was, hash)
				}
			}
			l.password("ann@example.com", "the right one")
			assert.True(t, wrote)
			assert.Equal(t, newHash, l.hash(), "the new password is not overwritten")
			assert.Equal(t, 0, l.live())
		})
	})
}

// The second look forgives another hash of the same password and nothing else.
func TestPasswordLogin_SecondReadForgivesAnotherHash(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		other, err := HashPassword("the right one")
		require.NoError(t, err)
		for name, tc := range map[string]struct {
			change func(a *Account)
			want   int
		}{
			"another hash of it":          {func(a *Account) {}, 200},
			"and another user":            {func(a *Account) { a.ID = "8" }, 401},
			"and another address":         {func(a *Account) { a.Email = "new@example.com" }, 401},
			"and another login":           {func(a *Account) { a.Login = "new" }, 401},
			"a hash that cannot be read":  {func(a *Account) { a.PasswordHash = unreadableHash }, 401},
			"no password any more":        {func(a *Account) { a.PasswordHash = "" }, 401},
			"a bcrypt hash of another":    {func(a *Account) { a.PasswordHash = bcryptHash(t, "the new one") }, 401},
			"an argon2id hash of another": {func(a *Account) { a.PasswordHash, _ = HashPassword("the new one") }, 401},
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				l.second = func() (*Account, error) {
					a := l.account
					a.PasswordHash = other
					tc.change(&a)
					return &a, nil
				}
				w := l.password("ann@example.com", "the right one")
				assert.Equal(t, tc.want, w.Code, w.Body.String())
				assert.Equal(t, map[int]int{200: 1, 401: 0}[tc.want], l.live())
			})
		}
	})
}

// An argon2id hash is not written again.
func TestPasswordLogin_NewHashIsNotStoredAgain(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.storeFn = func(next StorePassword) StorePassword {
			t.Error("stored")
			return next
		}
		assert.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
	})
}
