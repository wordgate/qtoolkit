package oidc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
	"github.com/zitadel/oidc/v3/pkg/oidc"
)

var (
	errInvalidToken = api.NewError(http.StatusUnauthorized, "invalid token")
	errNoStore      = api.NewError(http.StatusServiceUnavailable, "session store unavailable")
)

type grantKey struct{}

// From returns the grant whose access token Required has accepted.
func From(ctx context.Context) (Grant, bool) {
	g, ok := ctx.Value(grantKey{}).(Grant)
	return g, ok
}

// Required lets a request through only with an access token of this provider for
// the audience, which is the configured audience of a client. It reads the
// grant's session each time, so a grant that has ended is a 401 at once, and a 503
// if that read fails. It takes the token from the Authorization header only.
//
// The grant says which program acts for whom; it is not a session of the auth kit,
// whose middleware refuses these tokens as this one refuses the kit's.
func (p *Provider) Required(audience string) gin.HandlerFunc {
	return func(c *gin.Context) {
		g, aud, err := p.bearer(c.Request.Context(), bearerToken(c.Request))
		if err == nil && !slices.Contains(aud, audience) {
			err = errInvalidToken
		}
		if err != nil {
			if !errors.Is(err, errInvalidToken) {
				_ = c.Error(err)
				err = errNoStore
			}
			api.Fail(c, err)
			return
		}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), grantKey{}, *g))
		c.Next()
	}
}

// bearerToken is empty unless the request has a well-formed one.
func bearerToken(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || strings.ContainsAny(token, " \t") {
		return ""
	}
	return token
}

// bearer returns the live grant of an access token, and the token's audience. An
// ID token has no jti and is refused here.
func (p *Provider) bearer(ctx context.Context, token string) (*Grant, []string, error) {
	claims, err := p.verify(ctx, token)
	if err != nil {
		return nil, nil, errInvalidToken
	}
	id, ok := grantOf(claims.JWTID)
	if !ok {
		return nil, nil, errInvalidToken
	}
	g, err := p.liveGrant(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if g == nil {
		return nil, nil, errInvalidToken
	}
	return g, claims.Audience, nil
}

// userinfo is not the library's: that answers an ended grant with a 403 and an
// empty object, and any failure too.
func (p *Provider) userinfo(c *gin.Context) {
	ctx := c.Request.Context()
	token := bearerToken(c.Request)
	if c.Request.PostForm.Has("access_token") {
		if c.Request.Header.Get("Authorization") != "" {
			refuse(c, http.StatusBadRequest, "invalid_request", "send the token once")
			return
		}
		token = c.Request.PostForm.Get("access_token")
	}
	g, _, err := p.bearer(ctx, token)
	var claims map[string]any
	if err == nil {
		claims, err = p.users.UserInfo(ctx, *g)
	}
	if _, has := claims["sub"]; has && err == nil {
		err = fmt.Errorf("oidc: Users.UserInfo returned %q, a claim of the kit", "sub")
	}
	switch {
	case errors.Is(err, errInvalidToken), errors.Is(err, ErrDenied):
		c.Header("WWW-Authenticate", `Bearer error="invalid_token"`)
		refuse(c, http.StatusUnauthorized, "invalid_token", "")
	case err != nil:
		slog.ErrorContext(ctx, "oidc: request failed", "error", err)
		unavailable(c)
	default:
		answer := map[string]any{"sub": g.UserID}
		maps.Copy(answer, claims)
		c.JSON(http.StatusOK, answer)
	}
}

// RevokeToken ends the grant of a token. userID is empty if the token was neither a
// refresh token nor a good access token: then token is what the program sent.
func (s storage) RevokeToken(ctx context.Context, token, userID, clientID string) *oidc.Error {
	id, ok := grantOf(token)
	if userID == "" || !ok {
		return nil
	}
	g, err := s.p.storedGrant(ctx, id)
	if err != nil {
		return s.p.fail(ctx, err)
	}
	if g == nil || g.ClientID != clientID {
		return nil
	}
	if err := s.p.endGrant(ctx, id); err != nil {
		return s.p.fail(ctx, err)
	}
	return nil
}
