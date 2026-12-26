package oidc

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// spec/GrantApproval.tla checks the steps of an approval and of a code exchange.
// Change it with this file.

// reserved are the claims that say who a token is for and what it may be used as.
// An ID token with a jti, for example, would pass for an access token.
var reserved = []string{"iss", "sub", "aud", "exp", "iat", "nbf", "jti", "azp", "client_id", "at_hash", "c_hash",
	"nonce", "auth_time", "amr", "scope", "sid", "act"}

// claims asks the service for its claims, or whether the person may have the grant at all.
func (p *Provider) claims(ctx context.Context, g Grant) (TokenClaims, error) {
	claims, err := p.users.Tokens(ctx, g)
	if err != nil {
		return TokenClaims{}, err
	}
	for _, m := range []map[string]any{claims.ID, claims.Access} {
		for name := range m {
			if slices.Contains(reserved, name) {
				return TokenClaims{}, fmt.Errorf("oidc: Users.Tokens returned %q, a claim of the kit", name)
			}
		}
	}
	return claims, nil
}

// Approve gives the program what it asked for, and the scopes the page added, on behalf of the person whose
// session of the auth kit came with c. amr says how they signed in, such as "pwd"
// (RFC 8176). scopes are what the sign-in page adds to the request, such as the
// school the person picked ("org:7"): they join the requested scopes, each once, and
// each must be one the client is registered for. Otherwise the page is wrong and not
// the person: the error is plain, api.Fail answers 500, no grant is made and the
// request stays open. nil adds nothing. Send the browser to the returned address.
//
// Call it for a POST of the sign-in page, behind the auth kit's Optional or
// Required: those refuse a form of another site. Call it at once for a Silent
// request. Errors are for api.Fail: 401 if the person must sign in (again), 403 if
// Users.Tokens denies it, 404, 409 and 410 as from Request. A Silent request gets
// the address with which the program learns of a 401 or 403.
func (p *Provider) Approve(c *gin.Context, id string, scopes []string, amr ...string) (redirect string, err error) {
	ctx := c.Request.Context()
	row, err := p.loadRequest(c, id)
	if err != nil {
		return "", err
	}
	if row.answered() {
		return "", errAnswered
	}
	granted := slices.Clone(row.Params.Scopes)
	for _, add := range scopes {
		if len(p.clients[row.ClientID].grant([]string{add})) == 0 {
			return "", fmt.Errorf("oidc: Approve was given the scope %q, which client %q is not registered for", add, row.ClientID)
		}
		if !slices.Contains(granted, add) {
			granted = append(granted, add)
		}
	}
	s, err := p.session(c)
	if err != nil {
		return "", err
	}
	if p.recent(row, s) {
		g := Grant{ClientID: row.ClientID, Scopes: granted, AMR: amr}
		err = p.createGrant(ctx, s, g, func(tx *gorm.DB, grantID string) (bool, error) {
			done := p.open(tx, id).Update("grant_id", grantID)
			return done.RowsAffected == 1, done.Error
		})
	} else {
		err = errSignIn
	}
	if row.Params.Silent && errors.Is(err, errSignIn) {
		return p.close(ctx, row, "login_required")
	}
	if row.Params.Silent && errors.Is(err, errForbidden) {
		return p.close(ctx, row, "access_denied")
	}
	if err != nil {
		return "", err
	}
	return p.issuer + "/authorize/callback?id=" + row.ID, nil
}

// Deny tells the program that the person does not want to sign in to it. Send the
// browser to the returned address. Errors are as from Request.
func (p *Provider) Deny(c *gin.Context, id string) (redirect string, err error) {
	row, err := p.loadRequest(c, id)
	if err != nil {
		return "", err
	}
	return p.close(c.Request.Context(), row, "access_denied")
}

// open selects the request as long as it has no answer.
func (p *Provider) open(tx *gorm.DB, id string) *gorm.DB {
	return tx.Model(&requestRow{}).Where("id = ? AND grant_id IS NULL AND denied_at IS NULL AND expires_at > ?", id, p.time())
}

// close ends a request without a grant.
func (p *Provider) close(ctx context.Context, row *requestRow, code string) (redirect string, err error) {
	done := p.open(p.db.WithContext(ctx), row.ID).Update("denied_at", p.time())
	if done.Error != nil {
		return "", done.Error
	}
	if done.RowsAffected == 0 {
		return "", errAnswered
	}
	return errorRedirect(row.Params.RedirectURI, row.Params.State, code, ""), nil
}

// createGrant gives g, which has client, scopes and amr, to the person of the
// browser's session. attach writes the grant into the request or device code and
// reports whether that was still open.
func (p *Provider) createGrant(ctx context.Context, browser *auth.Session, g Grant, attach func(tx *gorm.DB, grantID string) (bool, error)) error {
	g.ID, g.UserID, g.AuthTime = rand.Text(), browser.UserID, browser.AuthTime
	if _, err := p.claims(ctx, g); errors.Is(err, ErrDenied) {
		return errForbidden
	} else if err != nil {
		return err
	}
	now := p.time()
	expires := now.Add(onlineTTL)
	if slices.Contains(g.Scopes, oidc.ScopeOfflineAccess) {
		expires = g.AuthTime.Add(p.sessionTTL)
		if idle := p.idleTTL(g.ClientID); idle > 0 {
			expires = now.Add(idle)
		}
	}
	err := p.sessions.Tx(ctx, func(tx auth.SessionTx) error {
		return tx.CreateSession(auth.Session{ID: g.ID, UserID: g.UserID, MFA: browser.MFA, AuthTime: g.AuthTime, ExpiresAt: expires})
	})
	if err != nil {
		return err
	}
	err = p.attachGrant(ctx, browser, g, expires, attach)
	if err != nil {
		// Nobody has a token for this session, so it is harmless if this fails too.
		if undo := p.endGrant(ctx, g.ID); undo != nil {
			slog.ErrorContext(ctx, "oidc: the session of a refused approval was not ended", "error", undo)
		}
	}
	return err
}

// idleTTL is how long a grant of the client lives after its last refresh; 0 if a
// refresh does not move its end.
func (p *Provider) idleTTL(clientID string) time.Duration {
	if cl := p.clients[clientID]; cl != nil {
		return cl.idleTTL
	}
	return 0
}

func (p *Provider) attachGrant(ctx context.Context, browser *auth.Session, g Grant, expires time.Time, attach func(*gorm.DB, string) (bool, error)) error {
	// Again, now that the grant's session exists: if RevokeUser ran before that, the
	// browser's session is dead here. If it runs later, it ends the grant itself.
	s, err := p.liveSession(ctx, browser.ID)
	if err != nil {
		return err
	}
	if s == nil {
		return errSignIn
	}
	return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if ok, err := attach(tx, g.ID); err != nil {
			return err
		} else if !ok {
			return errAnswered
		}
		return tx.Create(&grantRow{ID: g.ID, UserID: g.UserID, ClientID: g.ClientID, Scopes: g.Scopes, AMR: g.AMR,
			AuthTime: g.AuthTime, ExpiresAt: expires}).Error
	})
}

// storedGrant returns a grant whether or not it has ended; nil if there is none.
func (p *Provider) storedGrant(ctx context.Context, id string) (*Grant, error) {
	var row grantRow
	err := p.db.WithContext(ctx).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &Grant{ID: row.ID, UserID: row.UserID, ClientID: row.ClientID, Scopes: row.Scopes, AMR: row.AMR, AuthTime: row.AuthTime.UTC()}, nil
}

// liveGrant returns nil if the grant has ended. It is never called inside a
// transaction: it needs a connection, and the pool may have no second one.
func (p *Provider) liveGrant(ctx context.Context, id string) (*Grant, error) {
	s, err := p.liveSession(ctx, id)
	if err != nil || s == nil {
		return nil, err
	}
	return p.storedGrant(ctx, id)
}

// endGrant ends the grant also when the program has hung up.
func (p *Provider) endGrant(ctx context.Context, id string) error {
	return p.sessions.Tx(context.WithoutCancel(ctx), func(tx auth.SessionTx) error { return tx.Revoke(id, p.time()) })
}

func (s storage) AuthRequestByID(ctx context.Context, _ string) (op.AuthRequest, error) {
	return &authRequest{row: callFrom(ctx).request}, nil // the front has loaded it
}

// SaveAuthCode may run again when the browser loads the address again. Only the
// last code is good, and none once one was used.
func (s storage) SaveAuthCode(ctx context.Context, id, code string) error {
	done := s.p.db.WithContext(ctx).Model(&requestRow{}).
		Where("id = ? AND grant_id IS NOT NULL AND code_used_at IS NULL", id).
		Updates(map[string]any{"code_hash": hash(code), "code_expires_at": s.p.time().Add(codeTTL)})
	if done.Error != nil {
		return s.p.fail(ctx, done.Error)
	}
	if done.RowsAffected == 0 {
		return oidc.ErrInvalidRequest().WithDescription("the request has been used")
	}
	return nil
}

var errSpent = errors.New("the code is unknown, spent or expired, or its grant has ended")

// AuthRequestByCode spends a code. It is the first thing the library does with
// one, and the library checks client, redirect URI and PKCE afterwards: a code that
// is presented with a wrong one is gone.
func (s storage) AuthRequestByCode(ctx context.Context, code string) (op.AuthRequest, error) {
	p, call := s.p, callFrom(ctx)
	var row requestRow
	err := p.db.WithContext(ctx).Where("code_hash = ?", hash(code)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errSpent
	}
	if err != nil {
		return nil, p.fail(ctx, err)
	}
	g, err := p.liveGrant(ctx, *row.GrantID)
	if err != nil {
		return nil, p.fail(ctx, err)
	}
	if g == nil {
		return nil, errSpent
	}
	if row.CodeUsedAt == nil {
		// Before the code is spent, so that the program can try again if this fails.
		call.claims, err = p.claims(ctx, *g)
		if errors.Is(err, ErrDenied) {
			return nil, errSpent
		}
		if err != nil {
			return nil, p.fail(ctx, err)
		}
	}
	reused, err := p.spendCode(ctx, row.ID, row.CodeHash)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errSpent // replaced since it was read: it was never used
	}
	if err != nil {
		return nil, p.fail(ctx, err)
	}
	if reused {
		if err := p.endGrant(ctx, g.ID); err != nil {
			return nil, p.fail(ctx, err)
		}
		return nil, errSpent
	}
	if !call.arrived.Before(*row.CodeExpiresAt) {
		return nil, errSpent
	}
	call.grant = g
	return &authRequest{row: &row, tokenRequest: p.tokenRequest(g)}, nil
}

// spendCode marks the code of a request as used, or reports that it was. It returns
// gorm.ErrRecordNotFound if the request has another code by now.
func (p *Provider) spendCode(ctx context.Context, id string, codeHash []byte) (reused bool, err error) {
	err = p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var now requestRow
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND code_hash = ?", id, codeHash).Take(&now).Error
		if err != nil {
			return err
		}
		if reused = now.CodeUsedAt != nil; reused {
			return nil
		}
		return tx.Model(&requestRow{}).Where("id = ?", id).Update("code_used_at", p.time()).Error
	})
	return reused, err
}

func (storage) DeleteAuthRequest(context.Context, string) error { return nil } // Purge does

func (p *Provider) tokenRequest(g *Grant) *tokenRequest {
	return &tokenRequest{Grant: g, aud: p.audience(g.ClientID)}
}

// audience is that of an access token.
func (p *Provider) audience(clientID string) []string {
	if cl := p.clients[clientID]; cl != nil {
		return cl.audience()
	}
	return []string{clientID}
}

// accessToken returns ID and expiry of a new access token. The ID leads to the
// grant, so access tokens are not stored. The time runs from the request's
// arrival, so that none outlives a later revocation by more than tokenTTL.
func accessToken(c *call) (string, time.Time) {
	return c.grant.ID + "." + rand.Text(), c.arrived.Add(tokenTTL)
}

func grantOf(tokenID string) (grantID string, ok bool) {
	grantID, _, ok = strings.Cut(tokenID, ".")
	return grantID, ok && grantID != ""
}

func (s storage) CreateAccessToken(ctx context.Context, _ op.TokenRequest) (string, time.Time, error) {
	id, expires := accessToken(callFrom(ctx))
	return id, expires, nil
}

// GetPrivateClaimsFromRequest returns the claims of the access token. The library
// asks for the audience of the access token before this and for that of the ID
// token after it, with the same method.
func (s storage) GetPrivateClaimsFromRequest(ctx context.Context, r op.TokenRequest, _ []string) (map[string]any, error) {
	c := callFrom(ctx)
	claims := map[string]any{"auth_time": c.grant.AuthTime.Unix(), "scope": strings.Join(c.grant.Scopes, " ")}
	if len(c.grant.AMR) > 0 {
		claims["amr"] = c.grant.AMR
	}
	maps.Copy(claims, c.claims.Access)
	switch r := r.(type) {
	case *authRequest:
		r.aud = []string{c.grant.ClientID}
	case *refreshRequest:
		r.aud = []string{c.grant.ClientID}
	case *op.DeviceAuthorizationState:
		r.Audience = []string{c.grant.ClientID}
	default:
		return nil, fmt.Errorf("oidc: unexpected request %T", r)
	}
	return claims, nil
}

func (storage) SetUserinfoFromScopes(context.Context, *oidc.UserInfo, string, string, []string) error {
	return nil
}

// SetUserinfoFromRequest adds the service's claims to the ID token.
func (s storage) SetUserinfoFromRequest(ctx context.Context, info *oidc.UserInfo, _ op.IDTokenRequest, _ []string) error {
	c := callFrom(ctx)
	info.Subject, info.Claims = c.grant.UserID, c.claims.ID
	return nil
}
