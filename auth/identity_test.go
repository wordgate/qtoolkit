package auth

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account may hold several addresses. Whichever is typed, the code goes to that one,
// as it is stored, and is good for that one only.
func TestIdentity_TheCodeGoesToTheAddressThatWasTyped(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		school := uniq("ann") + "@school.example"
		l.others = []string{school}
		require.Equal(t, 200, l.post("/auth/code", `{"email":"`+strings.ToUpper(school)+`"}`).Code)
		m := l.mailed(t)
		assert.Equal(t, school, m.to, "to the stored spelling of the typed address, not to another of the account")
		assert.Equal(t, 422, l.post("/auth/code/login", `{"email":"ann@example.com","code":"`+m.code+`"}`).Code,
			"the code of one address opens nothing by another")
		assert.Equal(t, 200, l.post("/auth/code/login", `{"email":"`+school+`","code":"`+m.code+`"}`).Code)
	})
}

// The limits are the account's: another address of the same account gives no more guesses.
func TestIdentity_TheLimitsCountOnTheAccount(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		school := uniq("ann") + "@school.example"
		l.others = []string{school}
		for i := range limitAccountIP {
			typed := "ann@example.com"
			if i%2 == 1 {
				typed = school
			}
			require.Equal(t, 401, l.password(typed, "a wrong one").Code, "attempt %d", i+1)
		}
		assert.Equal(t, 429, l.password(school, "the right one").Code)
		assert.Equal(t, 429, l.password("ann@example.com", "the right one").Code)

		for range issuePerAcct {
			require.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`).Code)
		}
		assert.Equal(t, 429, l.post("/auth/code", `{"email":"`+school+`"}`).Code, "codes too")
	})
}

// A code proves who reads one mailbox for one account. Once the account no longer holds
// that address, the code opens nothing: not when the address is gone, nor when another
// account holds it now.
func TestIdentity_ACodeDiesWithItsAddress(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, change := range map[string]func(l *loginEnv, school string){
			"removed": func(l *loginEnv, _ string) { l.others = nil },
			"moved":   func(l *loginEnv, school string) { l.others = nil; l.anyone = true },
		} {
			t.Run(name, func(t *testing.T) {
				l := newLoginEnv(t, e)
				school := uniq("ann") + "@school.example"
				l.others = []string{school}
				require.Equal(t, 200, l.post("/auth/code", `{"email":"`+school+`"}`).Code)
				login := l.mailed(t).code
				require.Equal(t, 200, l.post("/auth/password/code", `{"email":"`+school+`"}`).Code)
				reset := l.mailed(t).code

				l.mu.Lock()
				change(l, school)
				l.mu.Unlock()
				assert.Equal(t, 422, l.post("/auth/code/login", `{"email":"`+school+`","code":"`+login+`"}`).Code)
				assert.Equal(t, 422, l.post("/auth/password", `{"email":"`+school+`","code":"`+reset+`","password":"the new one"}`).Code)
				assert.Equal(t, 200, l.password("ann@example.com", "the right one").Code, "the password stays")
			})
		}
	})
}

// The address goes away after the code was found right and before the password is stored.
func TestIdentity_StoringRefusesAnAddressThatWentMeanwhile(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		school := uniq("ann") + "@school.example"
		l.others = []string{school}
		require.Equal(t, 200, l.post("/auth/password/code", `{"email":"`+school+`"}`).Code)
		code := l.mailed(t).code
		l.storeFn = func(next StorePassword) StorePassword {
			return func(ctx context.Context, was Account, hash string) (bool, error) {
				l.mu.Lock()
				l.others = nil
				l.mu.Unlock()
				return next(ctx, was, hash)
			}
		}
		assert.Equal(t, 422, l.post("/auth/password", `{"email":"`+school+`","code":"`+code+`","password":"the new one"}`).Code)
		assert.Equal(t, 200, l.password("ann@example.com", "the right one").Code, "nothing was stored")
	})
}

// The handlers ask for an e-mail identity, with the value as it was typed: the service
// folds it as its database does.
func TestIdentity_FindIsAskedForTheTypedAddress(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		kit, _, _, r := httpKit(t, nil)
		require.NoError(t, r.SetTrustedProxies(nil))
		var mu sync.Mutex
		var asked []Identity
		find := func(_ context.Context, id Identity) (*Account, error) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, id)
			return nil, nil
		}
		r.POST("/auth/login", kit.PasswordLogin(NewLimiter(e.rdb), find, nil))
		r.POST("/auth/code", SendCode(newCodes(t, e), find, nil))
		l := &loginEnv{r: r, ip: "10.9.9.9"}
		l.password(" Ann@Example.com", "a wrong one")
		l.post("/auth/code", `{"email":"ANN@example.com "}`)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []Identity{{Email, " Ann@Example.com"}, {Email, "ANN@example.com "}}, asked)
	})
}
