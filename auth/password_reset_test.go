package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// passwordCode mails ann a code for a new password and returns it.
func (l *loginEnv) passwordCode(t *testing.T) string {
	t.Helper()
	w := l.post("/auth/password/code", `{"login":"ann@example.com"}`)
	require.Equal(t, 200, w.Code, w.Body.String())
	return l.mailed(t).code
}

func (l *loginEnv) setPassword(code, pw string, header ...string) *httptest.ResponseRecorder {
	return l.post("/auth/password", fmt.Sprintf(`{"login":"ann@example.com","code":%q,"password":%q}`, code, pw), header...)
}

func TestSetPassword(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		require.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
		require.Equal(t, 1, l.live())

		code := l.passwordCode(t)
		w := l.setPassword(code, "the new one", sameSite...)
		require.Equal(t, 200, w.Code, w.Body.String())
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.NotContains(t, w.Body.String(), "Token", "it starts no session")
		assert.Empty(t, setCookies(w))
		assert.Equal(t, 0, l.live(), "the old sessions are ended")

		assert.Equal(t, 401, l.password("ann@example.com", "the right one").Code)
		assert.Equal(t, 200, l.password("ann@example.com", "the new one").Code)
		again := l.setPassword(code, "another new one")
		assert.Equal(t, 422, again.Code, "the code was for the old password")
		assert.Equal(t, 200, l.password("ann@example.com", "the new one").Code)
	})
}

func TestSetPassword_AnotherSiteIsRefusedFirst(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		code := l.passwordCode(t)
		before := l.found.Load()
		for range checkPerAcctIP + 5 {
			require.Equal(t, 403, l.setPassword(code, "the new one", otherSite...).Code)
		}
		assert.Equal(t, before, l.found.Load())
		assert.Equal(t, 200, l.setPassword(code, "the new one").Code, "nothing was counted, the code is not spent")
	})
}

func TestSetPassword_AWeakPasswordDoesNotSpendTheCode(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		code := l.passwordCode(t)
		for range checkPerAcctIP + 5 {
			w := l.setPassword(code, "short")
			require.Equal(t, 422, w.Code)
			require.Contains(t, w.Body.String(), `"password"`)
		}
		assert.Equal(t, 200, l.setPassword(code, "the new one").Code)
	})
}

// A wrong code, no account and an account that gets no codes are one answer, and none
// of them stores anything or ends a session.
func TestSetPassword_RefusalsLookAlike(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		require.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
		was := l.account
		code := l.passwordCode(t)
		wrong := l.setPassword(wrongCode(code), "the new one")
		none := l.post("/auth/password", `{"login":"nobody@example.com","code":"123456","password":"the new one"}`)
		assert.Equal(t, 422, wrong.Code)
		assert.Equal(t, wrong.Code, none.Code)
		assert.Equal(t, wrong.Body.String(), none.Body.String())
		assert.Equal(t, was, l.account)
		assert.Equal(t, 1, l.live())
	})
}

// A code proves who read the mail for one account as it was: whatever changes about the
// account, the code is dead, for a login and for a new password.
func TestCodesOfAnAccountDieWhenItChanges(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, change := range map[string]func(a *Account){
			"address":  func(a *Account) { a.Email = "new@example.com" },
			"password": func(a *Account) { a.PasswordHash += "x" },
			// argon2id hashes are base64: two that differ in case are two passwords
			"case of the hash": func(a *Account) { a.PasswordHash = strings.ToUpper(a.PasswordHash) },
			"user":             func(a *Account) { a.ID = "8" },
			"login":            func(a *Account) { a.Login = "ann.renamed" },
			"no address":       func(a *Account) { a.Email = "" },
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				require.Equal(t, 200, l.post("/auth/code", `{"login":"ann@example.com"}`).Code)
				login, password := l.mailed(t).code, l.passwordCode(t)
				was := l.account
				change(&l.account)
				changed := l.account

				w := l.post("/auth/code/login", `{"login":"ann@example.com","code":"`+login+`"}`)
				assert.Equal(t, 422, w.Code, w.Body.String())
				assert.Equal(t, 0, l.live())
				w = l.setPassword(password, "the new one")
				assert.Equal(t, 422, w.Code, w.Body.String())
				assert.Equal(t, changed, l.account, "nothing is stored")

				// the codes were right: they are good for the account as it was
				l.account = was
				assert.Equal(t, 200, l.setPassword(password, "the new one").Code)
			})
		}
	})
}

// A code of one purpose is no code of the other: they are Codes with another prefix.
func TestSetPassword_ALoginCodeSetsNoPassword(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		require.Equal(t, 200, l.post("/auth/code", `{"login":"ann@example.com"}`).Code)
		assert.Equal(t, 422, l.setPassword(l.mailed(t).code, "the new one").Code)
	})
}

// The account changes after the code was found right and before the password is stored.
func TestSetPassword_AChangeMeanwhileWins(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		code := l.passwordCode(t)
		l.storeFn = func(next StorePassword) StorePassword {
			return func(ctx context.Context, was Account, hash string) (bool, error) {
				l.account.Email = "new@example.com"
				return next(ctx, was, hash)
			}
		}
		old := l.account.PasswordHash
		w := l.setPassword(code, "the new one")
		assert.Equal(t, 422, w.Code, w.Body.String())
		assert.Equal(t, old, l.account.PasswordHash)
	})
}

// A login with the old password that is running while the new one is set leaves no
// session: neither one that checked the password before, nor one that started its
// session between storing and ending the sessions.
func TestSetPassword_ARunningLoginLeavesNoSession(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		t.Run("all of it inside the login", func(t *testing.T) {
			l := newLoginEnv(t, e)
			code := l.passwordCode(t)
			l.found.Store(0)
			l.second = func() (*Account, error) { // the session exists, the account is read again
				require.Equal(t, 1, l.live())
				require.Equal(t, 200, l.setPassword(code, "the new one").Code)
				a := l.account
				return &a, nil
			}
			w := l.password("ann@example.com", "the right one")
			assert.Equal(t, 401, w.Code, w.Body.String())
			assert.NotContains(t, w.Body.String(), "Token")
			assert.Equal(t, 0, l.live())
		})
		t.Run("a session from before the new password is stored", func(t *testing.T) {
			l := newLoginEnv(t, e)
			code := l.passwordCode(t)
			l.storeFn = func(next StorePassword) StorePassword {
				return func(ctx context.Context, was Account, hash string) (bool, error) {
					require.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
					require.Equal(t, 1, l.live())
					return next(ctx, was, hash)
				}
			}
			require.Equal(t, 200, l.setPassword(code, "the new one").Code)
			assert.Equal(t, 0, l.live())
		})
	})
}

// A client that hangs up once its password is stored must not keep the old sessions
// alive.
func TestSetPassword_FinishesWithoutTheClient(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		code := l.passwordCode(t)
		ctx, cancel := context.WithCancel(context.Background())
		l.storeFn = func(next StorePassword) StorePassword {
			return func(ctx context.Context, was Account, hash string) (bool, error) {
				cancel()
				require.NoError(t, ctx.Err())
				return next(ctx, was, hash)
			}
		}
		l.kit.store = ctxStore{l.store}
		q := httptest.NewRequest("POST", "http://example.com/auth/password",
			strings.NewReader(fmt.Sprintf(`{"login":%q,"code":%q,"password":"the new one"}`, l.email, code))).WithContext(ctx)
		q.RemoteAddr = l.ip + ":1234"
		w := httptest.NewRecorder()
		l.r.ServeHTTP(w, q)
		assert.Equal(t, 200, w.Code, w.Body.String())
	})
}

// ctxStore ends no session, like a database, when the context has ended.
type ctxStore struct{ SessionStore }

func (s ctxStore) Tx(ctx context.Context, fn func(SessionTx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.SessionStore.Tx(ctx, fn)
}

func (s ctxStore) RevokeUser(ctx context.Context, userID string, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.SessionStore.RevokeUser(ctx, userID, now)
}

type noRevokeStore struct{ SessionStore }

func (noRevokeStore) RevokeUser(context.Context, string, time.Time) error {
	return errors.New("boom: secret detail")
}

func TestSetPassword_FailuresAreNoSuccess(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		t.Run("the store fails after the commit", func(t *testing.T) {
			l := newLoginEnv(t, e)
			require.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
			code := l.passwordCode(t)
			l.storeFn = func(next StorePassword) StorePassword {
				return func(ctx context.Context, was Account, hash string) (bool, error) {
					_, _ = next(ctx, was, hash)
					return false, errors.New("connection lost: secret detail")
				}
			}
			w := l.setPassword(code, "the new one")
			assert.Equal(t, 500, w.Code)
			assert.NotContains(t, w.Body.String(), "secret detail")
			assert.Equal(t, 0, l.live(), "the password may be stored, so the sessions end")
		})
		t.Run("the sessions cannot be ended", func(t *testing.T) {
			l := newLoginEnv(t, e)
			code := l.passwordCode(t)
			l.kit.store = noRevokeStore{l.store}
			w := l.setPassword(code, "the new one")
			assert.Equal(t, 503, w.Code)
			assert.NotContains(t, w.Body.String(), "secret detail")
		})
	})
}

// The login name need not be an address. Limits count on it, mail goes to the address.
func TestLoginNameThatIsNoAddress(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.account.Login = uniq("ann.smith")
		l.account.Email = "shared@example.com"
		require.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
		require.Equal(t, 200, l.post("/auth/code", `{"login":"ann@example.com"}`).Code)
		m := l.mailed(t)
		assert.Equal(t, "shared@example.com", m.to)
		assert.Equal(t, 200, l.post("/auth/code/login", `{"login":"ann@example.com","code":"`+m.code+`"}`).Code)
		assert.Equal(t, 200, l.setPassword(l.passwordCode(t), "the new one").Code)
		// nine more of the ten: the first login above cleared the counter
		for range limitAccountIP {
			require.NoError(t, l.limiter.Attempt(context.Background(), l.account.Login, l.ip))
		}
		assert.Equal(t, 429, l.password("ann@example.com", "the new one").Code, "counted on the stored login")
	})
}

// An account without an address signs in with its password and gets no codes; asking
// for one does not tell.
func TestAccountWithoutAnAddress(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.account.Email = ""
		require.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
		have := l.post("/auth/code", `{"login":"ann@example.com"}`)
		none := l.post("/auth/code", `{"login":"nobody@example.com"}`)
		assert.Equal(t, 200, have.Code)
		assert.Equal(t, none.Body.String(), have.Body.String())
		time.Sleep(50 * time.Millisecond)
		assert.Empty(t, l.mails)

		// even the code that was made up for it opens nothing
		_, rec := l.codes.slot(l.account)
		nonce, err := l.codes.read(context.Background(), rec)
		require.NoError(t, err)
		require.NotEmpty(t, nonce)
		w := l.post("/auth/code/login", `{"login":"ann@example.com","code":"`+l.codes.code(rec, nonce)+`"}`)
		assert.Equal(t, 422, w.Code, w.Body.String())
	})
}

func TestLimiter_Allow(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		ctx, key := context.Background(), uniq("invite:")
		l := NewLimiter(e.rdb)
		for i := range 3 {
			require.NoError(t, l.Allow(ctx, key, 3, time.Minute), "use %d", i+1)
		}
		assert.Equal(t, 429, status(t, l.Allow(ctx, key, 3, time.Minute)))
		assert.NoError(t, l.Allow(ctx, strings.ToUpper(key), 3, time.Minute), "a key counts exactly as given")
		assert.NoError(t, l.Allow(ctx, " "+key, 3, time.Minute))
		assert.NoError(t, l.Allow(ctx, key, 3, time.Hour), "another window is another counter")
		assert.NoError(t, l.WithPrefix("brand:").Allow(ctx, key, 3, time.Minute))
		assert.NoError(t, l.Attempt(ctx, key, "203.0.113.9"), "the login limits are apart")
		assert.Error(t, l.Allow(ctx, key, 3, time.Second-1), "a window that redis cannot keep")
		if e.clock != nil {
			e.clock(time.Minute + time.Second)
			assert.NoError(t, l.Allow(ctx, key, 3, time.Minute))
			e.kill()
			assert.Equal(t, 503, status(t, l.Allow(ctx, key, 3, time.Minute)))
		}
	})
}

func TestSendInBackground(t *testing.T) {
	for name, send := range map[string]func() error{
		"error": func() error { return errors.New("refused Ann@example.com, link https://x.example/i?t=abc") },
		"panic": func() error { panic("refused Ann@example.com, link https://x.example/i?t=abc") },
	} {
		t.Run(name, func(t *testing.T) {
			out := logs(t)
			ctx, cancel := context.WithCancel(context.Background())
			release, got := make(chan struct{}), make(chan error, 1)
			SendInBackground(ctx, func(ctx context.Context) error {
				<-release // SendInBackground has returned by then
				_, limited := ctx.Deadline()
				assert.True(t, limited, "sending ends at some time")
				got <- ctx.Err()
				return send()
			}, "ann@example.com", "https://x.example/i?t=abc")
			cancel()
			close(release)
			assert.NoError(t, <-got, "the request is over, the mail is not")
			require.Eventually(t, func() bool { return strings.Contains(out.String(), "refused [redacted], link [redacted]") },
				3*time.Second, 10*time.Millisecond, out.String())
			assert.NotContains(t, strings.ToLower(out.String()), "ann@example.com")
		})
	}
}
