package auth

import (
	"context"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Security review: SendCode counts a request only when there is an account. Once an
// address (IP) has used its 20 codes, with the attacker's own account, every further
// request answers 429 for an address with an account and 200 for one without: one
// request per address, no mail, nothing that stops the next one. The README names the
// 429 after 5 issues for the same address, which mails the user five times first.
func TestReview_OneRequestTellsWhetherAnAccountExists(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		own := uniq("attacker") + "@example.net"
		r := gin.New()
		require.NoError(t, r.SetTrustedProxies(nil))
		mails := make(chan mailed, 100)
		r.POST("/auth/code", SendCode(l.codes, func(_ context.Context, id Identity) (*Account, error) {
			if id.Value == own || id.Value == l.email {
				return &Account{ID: id.Value, Identity: id}, nil
			}
			return nil, nil
		}, func(_ context.Context, to Account, code string) error { mails <- mailed{to.Identity.Value, code}; return nil }))
		l.r = r
		for range issuePerIP {
			l.post("/auth/code", `{"email":"`+own+`"}`)
		}
		have := l.post("/auth/code", `{"email":"ann@example.com"}`)
		none := l.post("/auth/code", `{"email":"`+uniq("nobody")+`@example.com"}`)
		assert.Equal(t, none.Code, have.Code, "the first request for ann and the first for nobody")
		assert.Equal(t, none.Body.String(), have.Body.String())
	})
}

// The same cause: without an account redis is not asked, so while it is down the
// answer tells too.
func TestReview_RedisDownTellsWhetherAnAccountExists(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		if e.kill == nil {
			return // only miniredis can be stopped; the suite refuses a skipped test
		}
		l := newLoginEnv(t, e)
		e.kill()
		for _, path := range []string{"/auth/login", "/auth/code", "/auth/code/login", "/auth/password"} {
			have := l.post(path, `{"email":"ann@example.com","password":"long enough","code":"123456"}`)
			none := l.post(path, `{"email":"nobody@example.com","password":"long enough","code":"123456"}`)
			assert.Equal(t, none.Code, have.Code, path)
		}
	})
}
