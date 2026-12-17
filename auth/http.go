package auth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/api"
)

var errCrossOrigin = api.NewError(http.StatusForbidden, "cross-origin request rejected")

var errSessionStore = api.NewError(http.StatusServiceUnavailable, "session store unavailable")

// SetCookies puts the tokens in cookies for a browser: HttpOnly, Secure,
// SameSite=Lax, Path=/. Without auth.cookie_domain the names carry the __Host-
// prefix and the cookies have no Domain, as the browser demands for that prefix.
//
// It refuses a request from another site (http.CrossOriginProtection, with
// auth.trusted_origins exempt): it sets no cookie and returns an error that
// api.Fail answers with 403. A form on another site could otherwise sign the
// visitor in to the attacker's account. A GET, such as the callback of a social
// login, and a request without Origin and Sec-Fetch-Site (an app, curl) pass.
func (k *Kit) SetCookies(c *gin.Context, t Tokens) error {
	if err := RefuseCrossSite(c); err != nil {
		return err
	}
	k.setCookies(c, t)
	return nil
}

// RefuseCrossSite is the check SetCookies does: it returns a 403 error for a
// request from another site (auth.trusted_origins exempt), else nil. Call it first
// in a login route, before anything is counted or sent: a page on another site could
// otherwise use up the visitor's login limits through their browser.
func RefuseCrossSite(c *gin.Context) error {
	if err := newCrossOrigin().Check(c.Request); err != nil {
		return errCrossOrigin
	}
	return nil
}

// setCookies is SetCookies for a caller that has done the check.
func (k *Kit) setCookies(c *gin.Context, t Tokens) {
	domain := viper.GetString("auth.cookie_domain")
	access, refresh := cookieNames(domain)
	setCookie(c, access, t.AccessToken, t.ExpiresIn, domain)
	setCookie(c, refresh, t.RefreshToken, int(k.sessionTTL.Seconds()), domain)
}

func clearCookies(c *gin.Context) {
	domain := viper.GetString("auth.cookie_domain")
	access, refresh := cookieNames(domain)
	setCookie(c, access, "", -1, domain)
	setCookie(c, refresh, "", -1, domain)
}

func setCookie(c *gin.Context, name, value string, maxAge int, domain string) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: name, Value: value, Path: "/", Domain: domain, MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

// Mount adds POST /auth/refresh, POST /auth/logout and GET /.well-known/jwks.json.
//
// A browser sends its refresh token in a cookie and gets new cookies back, with
// nothing in the body. An app sends {"refresh_token": "..."} and gets the tokens
// in the body, without cookies. A request that authenticates with a cookie passes
// http.CrossOriginProtection. Both endpoints answer Cache-Control: no-store.
func (k *Kit) Mount(r gin.IRouter) {
	cop := newCrossOrigin()
	r.POST("/auth/refresh", k.refresh(cop))
	r.POST("/auth/logout", k.logout(cop))
	r.GET("/.well-known/jwks.json", func(c *gin.Context) { c.JSON(http.StatusOK, k.keys.jwks()) })
}

// credentials is what a refresh or logout request carries. A refresh token in the
// body wins over the one in the cookie, as an Authorization header wins over the
// access cookie.
type credentials struct {
	refresh, access string
	refreshInCookie bool // where the answer goes: cookies if the refresh token came in one
	// An app sends a refresh token in a JSON body or an access token as a bearer
	// token. A form on another site can send neither, so such a request needs no
	// cross-site check. Anything else does, even with no cookie at all: SameSite=Lax
	// keeps our cookies off a cross-site form post, but the response to a
	// top-level navigation may still set or clear cookies. Any other Authorization
	// header does not count: a browser adds "Basic" by itself to a form that posts
	// to https://user:pass@host/.
	fromApp bool
}

func readCredentials(c *gin.Context) credentials {
	var cr credentials
	domain := viper.GetString("auth.cookie_domain")
	accessName, refreshName := cookieNames(domain)

	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	if c.Request.Body != nil && strings.HasPrefix(c.ContentType(), "application/json") {
		_ = json.NewDecoder(io.LimitReader(c.Request.Body, 4096)).Decode(&body)
	}
	cr.refresh = body.RefreshToken
	if cr.refresh == "" {
		if ck, err := c.Request.Cookie(refreshName); err == nil && ck.Value != "" {
			cr.refresh, cr.refreshInCookie = ck.Value, true
		}
	}
	access, viaCookie, ok := token(c.Request, accessName)
	cr.access = access
	cr.fromApp = body.RefreshToken != "" || (ok && !viaCookie && access != "")
	return cr
}

// crossSite reports whether the request must be refused as a forgery.
func (cr credentials) crossSite(cop *http.CrossOriginProtection, r *http.Request) bool {
	return !cr.fromApp && cop.Check(r) != nil
}

func (k *Kit) refresh(cop *http.CrossOriginProtection) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		cr := readCredentials(c)
		if cr.crossSite(cop, c.Request) {
			api.Fail(c, errCrossOrigin)
			return
		}
		tokens, err := Tokens{}, error(errInvalidToken)
		if cr.refresh != "" {
			tokens, err = k.Refresh(c.Request.Context(), cr.refresh)
		}
		if err != nil {
			var e *api.Error
			switch {
			case errors.As(err, &e) && e.Code == http.StatusUnauthorized:
				clearCookies(c) // the token is dead: stop sending it
			case errors.As(err, &e):
			default:
				// The store failed, the token may be fine: keep the cookies, so
				// that a database hiccup does not log the user out.
				_ = c.Error(err)
				err = errSessionStore
			}
			api.Fail(c, err)
			return
		}
		if cr.refreshInCookie {
			k.setCookies(c, tokens)
			api.OK(c, gin.H{"expires_in": tokens.ExpiresIn})
			return
		}
		api.OK(c, gin.H{"access_token": tokens.AccessToken, "refresh_token": tokens.RefreshToken, "expires_in": tokens.ExpiresIn})
	}
}

// logout ends the session of the refresh token and of the access token it
// finds; either one is enough, because the access token may have expired. It
// succeeds, and clears the cookies, when there is nothing to end.
func (k *Kit) logout(cop *http.CrossOriginProtection) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		cr := readCredentials(c)
		if cr.crossSite(cop, c.Request) {
			api.Fail(c, errCrossOrigin)
			return
		}
		ctx := c.Request.Context()
		var err error
		if cr.refresh != "" {
			err = k.revokeByRefreshToken(ctx, cr.refresh)
		}
		if err == nil && cr.access != "" {
			if p, verr := k.Verify(ctx, cr.access); verr == nil {
				err = k.Revoke(ctx, p.SessionID)
			}
		}
		if err != nil {
			_ = c.Error(err)
			api.Fail(c, errSessionStore) // not a success: the session may still be alive
			return
		}
		clearCookies(c)
		api.OK(c, nil)
	}
}

func (k *Kit) revokeByRefreshToken(ctx context.Context, token string) error {
	hash := sha256.Sum256([]byte(token))
	return k.store.Tx(ctx, func(tx SessionTx) error {
		s, _, err := tx.LockByToken(hash)
		if err != nil || s == nil {
			return err
		}
		return tx.Revoke(s.ID, k.now())
	})
}

// RequireLive refuses a request whose session was revoked or has ended, which
// Required only notices when the access token expires. It reads the store, so
// use it on routes that cannot wait up to access_ttl. Run it after Required. A
// store failure is 503, not 401: the session may be fine.
func (k *Kit) RequireLive() gin.HandlerFunc {
	return func(c *gin.Context) {
		p, ok := From(c.Request.Context())
		if !ok {
			api.Fail(c, errInvalidToken)
			return
		}
		s, err := k.store.Session(c.Request.Context(), p.SessionID)
		if err != nil {
			_ = c.Error(err)
			api.Fail(c, errSessionStore)
			return
		}
		if s == nil || s.RevokedAt != nil || !k.now().Before(s.ExpiresAt) {
			api.Fail(c, errInvalidToken)
			return
		}
		c.Next()
	}
}
