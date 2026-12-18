package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loginEnv is the handlers on a router, with one account, ann@example.com, whose
// password is "the right one". find knows ann by any spelling of one of her addresses
// that differs only in non-ASCII letters, as a database collation does.
type loginEnv struct {
	kit     *Kit
	r       *gin.Engine
	limiter *Limiter
	codes   *Codes
	found   atomic.Int32 // calls of find
	mu      sync.Mutex   // for account, where requests run at the same time
	account Account      // what find returns for ann; a test may break it
	findErr error
	anyone  bool                     // every address is an account of its own
	second  func() (*Account, error) // what the second call of find answers
	store   *memStore
	mails   chan mailed
	mailFn  func(ctx context.Context, to, code string) error // nil: send to mails
	local   string                                           // ann's address is local@example.com, unique per test: redis may be shared
	email   string                                           // ann's first address, as stored
	others  []string                                         // ann's other addresses, as stored
	broken  func(a *Account)                                 // what find breaks in ann's account before it returns it
	ip      string
	storeFn func(next StorePassword) StorePassword // around storing a new password
}

var loginEnvs atomic.Int32

type mailed struct{ to, code string }

func newLoginEnv(t *testing.T, e redisEnv) *loginEnv {
	t.Helper()
	kit, store, _, r := httpKit(t, nil)
	require.NoError(t, r.SetTrustedProxies(nil))
	hash, err := HashPassword("the right one")
	require.NoError(t, err)
	n := loginEnvs.Add(1)
	local := uniq("ann")
	l := &loginEnv{local: local, email: local + "@example.com", ip: fmt.Sprintf("10.%d.%d.%d", time.Now().UnixNano()>>8&255, n/250, n%250+1),
		kit: kit, r: r, limiter: NewLimiter(e.rdb), codes: newCodes(t, e), mails: make(chan mailed, 100), store: store}
	l.account = Account{ID: uniq("7"), Identity: Identity{Email, l.email}, PasswordHash: hash}
	find := func(ctx context.Context, id Identity) (*Account, error) {
		n := l.found.Add(1)
		if n == 2 && l.second != nil {
			return l.second()
		}
		if l.findErr != nil {
			return nil, l.findErr
		}
		folded := strings.Map(func(r rune) rune {
			if r > 127 {
				return -1
			}
			return r
		}, strings.ToLower(id.Value))
		l.mu.Lock()
		defer l.mu.Unlock()
		a := l.account
		for _, stored := range append([]string{l.account.Identity.Value}, l.others...) {
			if id.Type == Email && folded == stored {
				a.Identity.Value = stored
				if l.broken != nil {
					l.broken(&a)
				}
				return &a, nil
			}
		}
		if l.anyone {
			return &Account{ID: id.Value, Identity: id}, nil
		}
		return nil, nil
	}
	mail := func(ctx context.Context, to Account, code string) error {
		if l.mailFn != nil {
			return l.mailFn(ctx, to.Identity.Value, code)
		}
		l.mails <- mailed{to.Identity.Value, code}
		return nil
	}
	storePassword := func(ctx context.Context, was Account, hash string) (bool, error) {
		if l.storeFn != nil {
			return l.storeFn(l.storePassword)(ctx, was, hash)
		}
		return l.storePassword(ctx, was, hash)
	}
	passwordCodes := l.codes.WithPrefix("password:")
	r.POST("/auth/login", kit.PasswordLogin(l.limiter, find, storePassword))
	r.POST("/auth/code", SendCode(l.codes, find, mail))
	r.POST("/auth/code/login", kit.CodeLogin(l.codes, find))
	r.POST("/auth/password/code", SendCode(passwordCodes, find, mail))
	r.POST("/auth/password", kit.SetPassword(passwordCodes, find, storePassword))
	return l
}

// storePassword is the UPDATE of StorePassword.
func (l *loginEnv) storePassword(_ context.Context, was Account, hash string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	holds := was.Identity == l.account.Identity || was.Identity.Type == Email && slices.Contains(l.others, was.Identity.Value)
	if l.account.ID != was.ID || l.account.PasswordHash != was.PasswordHash || !holds {
		return false, nil
	}
	l.account.PasswordHash = hash
	return true, nil
}

func (l *loginEnv) post(path, body string, header ...string) *httptest.ResponseRecorder {
	body = strings.ReplaceAll(strings.ReplaceAll(body, "anén@example.com", l.local+"é@example.com"), "ann@example.com", l.email)
	r := httptest.NewRequest("POST", "http://example.com"+path, strings.NewReader(body))
	r.RemoteAddr = l.ip + ":1234"
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	l.r.ServeHTTP(w, r)
	return w
}

func (l *loginEnv) password(login, pw string, header ...string) *httptest.ResponseRecorder {
	return l.post("/auth/login", fmt.Sprintf(`{"email":%q,"password":%q}`, login, pw), header...)
}

var (
	otherSite = []string{"Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example"}
	sameSite  = []string{"Sec-Fetch-Site", "same-origin", "Origin", "http://example.com"}
)

func TestPasswordLogin_AppGetsTokensInTheBody(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		w := l.password("ann@example.com", "the right one")
		require.Equal(t, 200, w.Code, w.Body.String())
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.Empty(t, setCookies(w))
		assert.Contains(t, w.Body.String(), `"accessToken"`)
		assert.Contains(t, w.Body.String(), `"refreshToken"`)
	})
}

func TestPasswordLogin_BrowserGetsCookies(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		w := l.password("ann@example.com", "the right one", sameSite...)
		require.Equal(t, 200, w.Code)
		w = l.post("/auth/login?cookies=1", `{"email":"ann@example.com","password":"the right one"}`, "Sec-Fetch-Site", "same-origin")
		require.Equal(t, 200, w.Code, w.Body.String())
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.Len(t, setCookies(w), 2)
		assert.NotContains(t, w.Body.String(), "accessToken")
		assert.NotContains(t, w.Body.String(), "refreshToken")
	})
}

func TestPasswordLogin_WrongPasswordAndNoAccountLookAlike(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		var calls atomic.Int32
		orig := comparePasswordAndHash
		comparePasswordAndHash = func(pw, hash string) (bool, error) { calls.Add(1); return orig(pw, hash) }
		t.Cleanup(func() { comparePasswordAndHash = orig })

		wrong := l.password("ann@example.com", "a wrong one")
		missing := l.password("nobody@example.com", "a wrong one")
		assert.Equal(t, 401, wrong.Code)
		assert.Equal(t, wrong.Code, missing.Code)
		assert.Equal(t, wrong.Body.String(), missing.Body.String())
		assert.EqualValues(t, 2, calls.Load(), "a missing account takes as long as a wrong password")
		assert.Equal(t, "no-store", missing.Header().Get("Cache-Control"))
	})
}

func TestPasswordLogin_BadBody(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		for name, body := range map[string]string{
			"not json":         "login=ann@example.com",
			"no password":      `{"email":"ann@example.com"}`,
			"no login":         `{"password":"the right one"}`,
			"too large":        `{"email":"` + strings.Repeat("a", 2<<20) + `","password":"x"}`,
			"two documents":    `{"email":"ann@example.com","password":"x"}{}`,
			"wrong field type": `{"email":1,"password":"x"}`,
		} {
			w := l.post("/auth/login", body)
			assert.Equal(t, 422, w.Code, name)
		}
		assert.EqualValues(t, 0, l.found.Load(), "nothing is looked up for a bad body")
	})
}

func TestPasswordLogin_AnotherSiteIsRefusedFirst(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		for range 30 {
			w := l.password("ann@example.com", "the right one", otherSite...)
			require.Equal(t, 403, w.Code)
			assert.Empty(t, setCookies(w))
			assert.NotContains(t, w.Body.String(), "Token")
		}
		assert.EqualValues(t, 0, l.found.Load(), "no lookup for another site")
		// nothing was counted: 10 wrong attempts are allowed, and the 11th is the first to be refused
		for i := range 10 {
			require.Equal(t, 401, l.password("ann@example.com", "a wrong one").Code, "attempt %d", i+1)
		}
		assert.Equal(t, 429, l.password("ann@example.com", "a wrong one").Code)
	})
}

func TestPasswordLogin_CountsTheStoredAddress(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		var last int
		for i := range limitAccountIP + 2 {
			// each spelling is a different string to the limiter, one account to the database
			last = l.password(l.local+strings.Repeat("é", i)+"@example.com", "a wrong one").Code
		}
		assert.Equal(t, 429, last, "spellings the lookup treats as one account share one counter")
	})
}

func TestPasswordLogin_SuccessClearsTheAccountCounter(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		for range limitAccountIP - 1 {
			require.Equal(t, 401, l.password("ann@example.com", "a wrong one").Code)
		}
		require.Equal(t, 200, l.password("ann@example.com", "the right one").Code)
		for i := range limitAccountIP - 1 {
			require.Equal(t, 401, l.password("ann@example.com", "a wrong one").Code, "after the good login, attempt %d", i+1)
		}
	})
}

func TestPasswordLogin_TooManyIsNotALogin(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		for range limitAccountIP {
			l.password("ann@example.com", "a wrong one")
		}
		w := l.password("ann@example.com", "the right one")
		assert.Equal(t, 429, w.Code, "counted before the password is checked, so the right one is refused too")
		assert.NotContains(t, w.Body.String(), "Token")
	})
}

func TestPasswordLogin_AccountWithoutIDOrWithAnotherIdentityIsAnError(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, mutate := range map[string]func(a *Account){
			"no id":                func(a *Account) { a.ID = "" },
			"no address":           func(a *Account) { a.Identity.Value = "" },
			"another kind of one":  func(a *Account) { a.Identity.Type = "google" },
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				l.broken = mutate
				w := l.password("ann@example.com", "the right one")
				assert.Equal(t, 500, w.Code, w.Body.String())
				assert.NotContains(t, w.Body.String(), "Token")
				assert.Empty(t, setCookies(w))
				code := l.post("/auth/code/login", `{"email":"ann@example.com","code":"123456"}`)
				assert.Equal(t, 500, code.Code, "also for a code login")
				assert.Empty(t, l.mails)
				l.post("/auth/code", `{"email":"ann@example.com"}`)
				time.Sleep(50 * time.Millisecond)
				assert.Empty(t, l.mails, "no mail for a broken account")
			})
		}
	})
}

func TestPasswordLogin_FindFailureIs500(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		l.findErr = errors.New("database down")
		for _, path := range []string{"/auth/login", "/auth/code", "/auth/code/login"} {
			w := l.post(path, `{"email":"ann@example.com","password":"x","code":"123456"}`)
			assert.Equal(t, 500, w.Code, path)
			assert.NotContains(t, w.Body.String(), "database down", path)
		}
	})
}

// sendCode

func (l *loginEnv) mailed(t *testing.T) mailed {
	t.Helper()
	select {
	case m := <-l.mails:
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("no mail was sent")
		return mailed{}
	}
}

func TestSendCode_MailsTheStoredAddressAndAnswersTheSame(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		have := l.post("/auth/code", `{"email":"anén@example.com"}`)
		none := l.post("/auth/code", `{"email":"nobody@example.com"}`)
		require.Equal(t, 200, have.Code, have.Body.String())
		assert.Equal(t, have.Code, none.Code)
		assert.Equal(t, have.Body.String(), none.Body.String())
		assert.Equal(t, "no-store", have.Header().Get("Cache-Control"))
		m := l.mailed(t)
		assert.Equal(t, l.email, m.to, "to the stored address, not the typed one")
		assert.Regexp(t, `^[0-9]{6}$`, m.code)
		select {
		case m := <-l.mails:
			t.Errorf("a second mail, to %s", m.to)
		case <-time.After(100 * time.Millisecond):
		}
	})
}

func TestSendCode_AnotherSiteIsRefusedFirst(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		for range issuePerIP + 10 {
			w := l.post("/auth/code", `{"email":"ann@example.com"}`, otherSite...)
			require.Equal(t, 403, w.Code)
		}
		assert.EqualValues(t, 0, l.found.Load())
		assert.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`).Code, "the limits are untouched")
		l.mailed(t)
	})
}

func TestSendCode_TheMailGetsAContextThatOutlivesTheRequest(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		release, got := make(chan struct{}), make(chan error, 1)
		l.mailFn = func(ctx context.Context, to, code string) error {
			<-release
			got <- ctx.Err()
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		q := httptest.NewRequest("POST", "http://example.com/auth/code", strings.NewReader(`{"email":"`+l.email+`"}`)).WithContext(ctx)
		q.Header.Set("Content-Type", "application/json")
		q.RemoteAddr = l.ip + ":1234"
		w := httptest.NewRecorder()
		l.r.ServeHTTP(w, q)
		require.Equal(t, 200, w.Code, "the answer does not wait for the mail")
		cancel() // the request is over
		close(release)
		select {
		case err := <-got:
			assert.NoError(t, err, "the mail's context is still alive")
		case <-time.After(3 * time.Second):
			t.Fatal("mail was not called")
		}
	})
}

// logs captures what slog writes while a test runs.
func logs(t *testing.T) *syncBuffer {
	t.Helper()
	b := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestSendCode_MailFailureAndPanicAreLoggedNotFatal(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, fn := range map[string]func(context.Context, string, string) error{
			"error": func(context.Context, string, string) error { return errors.New("smtp refused") },
			"panic": func(context.Context, string, string) error { panic("template broke") },
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				out := logs(t)
				l.mailFn = fn
				w := l.post("/auth/code", `{"email":"ann@example.com"}`)
				assert.Equal(t, 200, w.Code)
				want := map[string]string{"error": "smtp refused", "panic": "template broke"}[name]
				require.Eventually(t, func() bool { return strings.Contains(out.String(), want) }, 3*time.Second, 10*time.Millisecond, out.String())
				assert.NotContains(t, out.String(), l.email, "the address stays out of the log")
			})
		}
	})
}

func TestSendCode_BadBody(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		assert.Equal(t, 422, l.post("/auth/code", `{}`).Code)
		assert.Equal(t, 422, l.post("/auth/code", `nope`).Code)
	})
}

// codeLogin

func TestCodeLogin(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		require.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`).Code)
		m := l.mailed(t)

		wrong := l.post("/auth/code/login", fmt.Sprintf(`{"email":"ann@example.com","code":%q}`, wrongCode(m.code)))
		assert.Equal(t, 422, wrong.Code)
		none := l.post("/auth/code/login", `{"email":"nobody@example.com","code":"123456"}`)
		assert.Equal(t, wrong.Code, none.Code, "no account answers like a wrong code")
		assert.Equal(t, wrong.Body.String(), none.Body.String())
		assert.Equal(t, "no-store", none.Header().Get("Cache-Control"))

		w := l.post("/auth/code/login", fmt.Sprintf(`{"email":"anén@example.com","code":%q}`, m.code))
		require.Equal(t, 200, w.Code, w.Body.String())
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.Contains(t, w.Body.String(), `"refreshToken"`)
		assert.Empty(t, setCookies(w))

		w = l.post("/auth/code/login?cookies=1", fmt.Sprintf(`{"email":"ann@example.com","code":%q}`, m.code), "Sec-Fetch-Site", "same-origin")
		require.Equal(t, 200, w.Code, "the code is still good for ten seconds: %s", w.Body.String())
		assert.Len(t, setCookies(w), 2)
		assert.NotContains(t, w.Body.String(), "refreshToken")
	})
}

func TestCodeLogin_AnotherSiteIsRefusedFirst(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		require.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`).Code)
		m := l.mailed(t)
		before := l.found.Load()
		for range checkPerAcctIP + 5 {
			w := l.post("/auth/code/login", fmt.Sprintf(`{"email":"ann@example.com","code":%q}`, wrongCode(m.code)), otherSite...)
			require.Equal(t, 403, w.Code)
		}
		assert.Equal(t, before, l.found.Load())
		// nothing was counted and the code is not spent
		assert.Equal(t, 200, l.post("/auth/code/login", fmt.Sprintf(`{"email":"ann@example.com","code":%q}`, m.code)).Code)
	})
}

func TestCodes_BrandsHaveTheirOwnCodes(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		a, b := l.codes.WithPrefix("brand-a:"), l.codes.WithPrefix("brand-b:")
		code, err := a.Issue(context.Background(), l.email, "203.0.113.1")
		require.NoError(t, err)
		assert.NoError(t, a.Check(context.Background(), l.email, l.ip, code))
		assert.Error(t, b.Check(context.Background(), l.email, l.ip, code), "a code of brand a is no code of brand b")
		other, err := b.Issue(context.Background(), l.email, "203.0.113.1")
		require.NoError(t, err)
		assert.NotEqual(t, code, other)
	})
}

// live counts the sessions that are not revoked.
func (l *loginEnv) live() int {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	n := 0
	for _, s := range l.store.sessions {
		if s.RevokedAt == nil {
			n++
		}
	}
	return n
}

// The account is read again after Login. Whatever the second read says besides "the
// same account, the same hash", the new session is ended and nothing leaves.
func TestPasswordLogin_SecondReadDecides(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, tc := range map[string]struct {
			second func(l *loginEnv) (*Account, error)
			want   int
		}{
			"password changed": {func(l *loginEnv) (*Account, error) { a := l.account; a.PasswordHash = "changed"; return &a, nil }, 401},
			"another user":     {func(l *loginEnv) (*Account, error) { a := l.account; a.ID = "8"; return &a, nil }, 401},
			"account gone":     {func(l *loginEnv) (*Account, error) { return nil, nil }, 401},
			"find fails":       {func(l *loginEnv) (*Account, error) { return nil, errors.New("replica lag") }, 500},
			"same":             {func(l *loginEnv) (*Account, error) { a := l.account; return &a, nil }, 200},
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				l.second = func() (*Account, error) { return tc.second(l) }
				w := l.password("ann@example.com", "the right one")
				assert.Equal(t, tc.want, w.Code, w.Body.String())
				if tc.want == 200 {
					assert.Equal(t, 1, l.live())
					return
				}
				assert.NotContains(t, w.Body.String(), "Token")
				assert.Empty(t, setCookies(w))
				assert.Equal(t, 0, l.live(), "the session of the failed login is ended")
			})
		}
	})
}

// The same for a code: it proves who reads the stored address, and the address may
// change, with RevokeUser, between the check of the code and the new session.
func TestCodeLogin_SecondReadDecides(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, tc := range map[string]struct {
			second func(l *loginEnv) (*Account, error)
			want   int
		}{
			"address changed":  {func(l *loginEnv) (*Account, error) { a := l.account; a.Identity.Value = "new@example.com"; return &a, nil }, 422},
			"password changed": {func(l *loginEnv) (*Account, error) { a := l.account; a.PasswordHash = "changed"; return &a, nil }, 422},
			"another user":     {func(l *loginEnv) (*Account, error) { a := l.account; a.ID = "8"; return &a, nil }, 422},
			"account gone":     {func(l *loginEnv) (*Account, error) { return nil, nil }, 422},
			"find fails":       {func(l *loginEnv) (*Account, error) { return nil, errors.New("replica lag") }, 500},
			"same":             {func(l *loginEnv) (*Account, error) { a := l.account; return &a, nil }, 200},
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				require.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`).Code)
				m := l.mailed(t)
				l.found.Store(0)
				l.second = func() (*Account, error) { return tc.second(l) }
				w := l.post("/auth/code/login", fmt.Sprintf(`{"email":"ann@example.com","code":%q}`, m.code))
				assert.Equal(t, tc.want, w.Code, w.Body.String())
				if tc.want == 200 {
					assert.Equal(t, 1, l.live())
					return
				}
				assert.NotContains(t, w.Body.String(), "Token")
				assert.Empty(t, setCookies(w))
				assert.Equal(t, 0, l.live(), "the session of the failed login is ended")
			})
		}
	})
}

// A sign-up code may exist for the address of a missing account: it must not log in.
func TestCodeLogin_MissingAccountWithARightCodeGetsNoSession(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		typed := uniq("newcomer") + "@example.com"
		code, err := l.codes.Issue(context.Background(), typed, l.ip)
		require.NoError(t, err)
		w := l.post("/auth/code/login", fmt.Sprintf(`{"email":%q,"code":%q}`, typed, code))
		assert.Equal(t, 422, w.Code, w.Body.String())
		assert.NotContains(t, w.Body.String(), "Token")
		assert.Empty(t, setCookies(w))
		assert.Equal(t, 0, l.live(), "no session")
	})
}

func TestRedact(t *testing.T) {
	assert.Equal(t, "550 [redacted]: user unknown, code [redacted]",
		redact("550 Ann@Example.COM: user unknown, code 123456", "ann@example.com", "123456"))
	assert.Equal(t, "[redacted] [redacted]", redact("ann@x.com ANN@X.COM", "ann@x.com"))
	assert.Equal(t, "code [redacted]", redact("code 123456", "34", "123456"), "the longest secret first")
	assert.Equal(t, "nothing", redact("nothing", "ann@x.com", ""))
}

func TestSendCode_ErrorAndPanicTextHoldNeitherAddressNorCode(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, fn := range map[string]func(context.Context, string, string) error{
			"error": func(_ context.Context, to, code string) error {
				return fmt.Errorf("refused %s (code %s)", strings.ToUpper(to), code)
			},
			"panic": func(_ context.Context, to, code string) error { panic("template " + code + " for " + to) },
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				out := logs(t)
				var sent mailed
				l.mailFn = func(ctx context.Context, to, code string) error {
					sent = mailed{to, code}
					defer func() { l.mails <- sent }()
					return fn(ctx, to, code)
				}
				require.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`).Code)
				m := l.mailed(t)
				require.Eventually(t, func() bool { return strings.Contains(out.String(), "[redacted]") }, 3*time.Second, 10*time.Millisecond, out.String())
				assert.NotContains(t, strings.ToLower(out.String()), l.email)
				assert.NotContains(t, out.String(), m.code)
			})
		}
	})
}

// A hash of an unknown kind can never match. The client reads the same 401, so the log
// has to say why nobody gets in, without the hash.
func TestPasswordLogin_UnreadableHashIsLogged(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		out := logs(t)
		l.account.PasswordHash = unreadableHash
		w := l.password(l.email, "the right one")
		assert.Equal(t, 401, w.Code)
		assert.Contains(t, w.Body.String(), "wrong login or password")
		assert.Contains(t, out.String(), "password hash cannot be read")
		assert.Contains(t, out.String(), "account=7")
		assert.NotContains(t, out.String(), unreadableHash)
		assert.NotContains(t, out.String(), "the right one")
	})
}
