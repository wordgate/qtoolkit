package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/api"
)

type principalKey struct{}

// From returns who the request acts for. It reads the request context, so
// services, GORM hooks and tenant.Bind can use it without Gin.
func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// cookieNames returns the names of the access and refresh cookies. Without a
// cookie domain they carry the __Host- prefix, which the browser only accepts
// with Secure, Path=/ and no Domain; with one the prefix cannot be used.
func cookieNames(domain string) (access, refresh string) {
	prefix := ""
	if domain == "" {
		prefix = "__Host-"
	}
	return prefix + "auth_access", prefix + "auth_refresh"
}

// Required lets a request through only with a valid access token and answers
// 401 otherwise. Optional lets a request without any token through as a guest;
// a token that is present must still be valid.
func (v *Verifier) Required() gin.HandlerFunc { return v.handler(true) }

// Optional: see Required.
func (v *Verifier) Optional() gin.HandlerFunc { return v.handler(false) }

// handler reads the token from Authorization: Bearer or, when that header is
// absent, from the access cookie. A request that authenticates with the cookie
// must pass http.CrossOriginProtection (auth.trusted_origins are exempt); a
// bearer token cannot be sent by another site on its own, so it needs no check.
// It panics at setup when auth.trusted_origins holds a bad origin.
func (v *Verifier) handler(required bool) gin.HandlerFunc {
	cop := newCrossOrigin()
	cookie, _ := cookieNames(viper.GetString("auth.cookie_domain"))

	return func(c *gin.Context) {
		raw, viaCookie, ok := token(c.Request, cookie)
		if !ok {
			api.Fail(c, errInvalidToken)
			return
		}
		if viaCookie {
			if err := cop.Check(c.Request); err != nil {
				api.Fail(c, api.NewError(http.StatusForbidden, "cross-origin request rejected"))
				return
			}
		}
		if raw == "" {
			if required {
				api.Fail(c, errInvalidToken)
				return
			}
			c.Next()
			return
		}
		p, err := v.Verify(c.Request.Context(), raw)
		if err != nil {
			api.Fail(c, err)
			return
		}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), principalKey{}, p))
		c.Next()
	}
}

// newCrossOrigin is the check for requests that authenticate with a cookie:
// auth.trusted_origins may send them from another origin. It panics when an
// entry is not an origin.
func newCrossOrigin() *http.CrossOriginProtection {
	cop := http.NewCrossOriginProtection()
	for _, o := range viper.GetStringSlice("auth.trusted_origins") {
		if err := cop.AddTrustedOrigin(o); err != nil {
			panic(fmt.Sprintf("auth.trusted_origins: invalid origin %q", o))
		}
	}
	return cop
}

// token finds the access token. ok is false for an Authorization header that is
// not a well-formed bearer token; the cookie is then not consulted. raw is empty
// when the request carries no token.
func token(r *http.Request, cookie string) (raw string, viaCookie, ok bool) {
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, rest, _ := strings.Cut(h, " ")
		if !strings.EqualFold(scheme, "Bearer") || rest == "" || strings.ContainsAny(rest, " \t") {
			return "", false, false
		}
		return rest, false, true
	}
	if ck, err := r.Cookie(cookie); err == nil && ck.Value != "" {
		return ck.Value, true, true
	}
	return "", false, true
}

// RequireMFA answers 403 unless the session has MFA and it was proven within
// maxAge. It must run after Required or Optional; with no principal it is 401.
func RequireMFA(maxAge time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, ok := From(c.Request.Context())
		if !ok {
			api.Fail(c, errInvalidToken)
			return
		}
		if !p.MFA || time.Since(p.AuthTime) > maxAge {
			api.Fail(c, api.NewError(http.StatusForbidden, "multi-factor authentication required"))
			return
		}
		c.Next()
	}
}
