package auth

import (
	"context"
	"errors"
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
//
// They know the token only: after Kit.Revoke or Kit.RevokeUser it passes until it
// expires, at most access_ttl. A service that has the sessions uses the Kit's own
// Required and Optional, which read them.
func (v *Verifier) Required() gin.HandlerFunc { return v.handler(true, nil) }

// Optional: see Required.
func (v *Verifier) Optional() gin.HandlerFunc { return v.handler(false, nil) }

// Required is the Verifier's Required and also reads the session, on every request:
// one that was revoked or has ended is a 401 at once. If the store fails the answer is
// 503, not 401: the session may be fine. kit.Verifier.Required() leaves the read out.
//
// A browser keeps the access cookie as long as the session, its token expires after
// access_ttl. When the token in the cookie is refused, or the cookie is missing, and
// the refresh cookie is there, Required and Optional renew both cookies, as
// POST /auth/refresh does, and go on with the new token: a page that is opened by a
// link has no script that could refresh. If the session has ended they clear the
// cookies; Optional then sees a guest. A bearer token is never renewed.
func (k *Kit) Required() gin.HandlerFunc { return k.handler(true, k) }

// Optional lets a request without any token through as a guest. A token that is
// present needs a live session, as in Required, which also says how the cookies
// are renewed.
func (k *Kit) Optional() gin.HandlerFunc { return k.handler(false, k) }

// live refuses a principal whose session is revoked, over or gone.
func (k *Kit) live(c *gin.Context, p Principal) error {
	s, err := k.store.Session(c.Request.Context(), p.SessionID)
	if err != nil {
		_ = c.Error(err)
		return errSessionStore
	}
	if s == nil || s.RevokedAt != nil || !k.now().Before(s.ExpiresAt) {
		return errInvalidToken
	}
	return nil
}

// renew exchanges the refresh cookie for new cookies and returns the new access
// token. An error is for api.Fail; a 401 has cleared the cookies.
func (k *Kit) renew(c *gin.Context, refresh string) (string, error) {
	tokens, err := k.Refresh(c.Request.Context(), refresh)
	switch {
	case errors.Is(err, errInvalidToken):
		clearCookies(c)
		return "", err
	case err != nil:
		_ = c.Error(err)
		return "", errSessionStore
	}
	c.Header("Cache-Control", "no-store")
	k.setCookies(c, tokens)
	return tokens.AccessToken, nil
}

// handler reads the token from Authorization: Bearer or, when that header is
// absent, from the access cookie. A request that authenticates with a cookie
// must pass http.CrossOriginProtection (auth.trusted_origins are exempt); a
// bearer token cannot be sent by another site on its own, so it needs no check.
// k, unless nil, reads the session of a token that verified and renews the
// cookies of a browser.
// It panics at setup when auth.trusted_origins holds a bad origin.
func (v *Verifier) handler(required bool, k *Kit) gin.HandlerFunc {
	cop := newCrossOrigin()
	cookie, refreshCookie := cookieNames(viper.GetString("auth.cookie_domain"))

	return func(c *gin.Context) {
		raw, viaCookie, ok := token(c.Request, cookie)
		if !ok {
			api.Fail(c, errInvalidToken)
			return
		}
		refresh := ""
		if k != nil && c.GetHeader("Authorization") == "" {
			if ck, err := c.Request.Cookie(refreshCookie); err == nil {
				refresh = ck.Value
			}
		}
		if viaCookie || refresh != "" {
			if err := cop.Check(c.Request); err != nil {
				api.Fail(c, api.NewError(http.StatusForbidden, "cross-origin request rejected"))
				return
			}
		}
		if raw == "" && refresh == "" {
			if required {
				api.Fail(c, errInvalidToken)
				return
			}
			c.Next()
			return
		}
		p, err := v.check(c, raw, k)
		if errors.Is(err, errInvalidToken) && refresh != "" {
			if raw, err = k.renew(c, refresh); err == nil {
				p, err = v.Verify(c.Request.Context(), raw)
			} else if errors.Is(err, errInvalidToken) && !required {
				c.Next() // the session has ended: a guest
				return
			}
		}
		if err != nil {
			api.Fail(c, err)
			return
		}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), principalKey{}, p))
		c.Next()
	}
}

// check verifies raw and, with k, that its session is live. No token is a 401.
func (v *Verifier) check(c *gin.Context, raw string, k *Kit) (Principal, error) {
	if raw == "" {
		return Principal{}, errInvalidToken
	}
	p, err := v.Verify(c.Request.Context(), raw)
	if err == nil && k != nil {
		err = k.live(c, p)
	}
	return p, err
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
