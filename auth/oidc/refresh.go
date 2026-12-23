package oidc

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"github.com/wordgate/qtoolkit/auth"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// spec/GrantRefresh.tla checks the steps of a refresh. Change it with this file.

// refreshRequest is a grant that is being refreshed. It accepts a request for
// fewer scopes and keeps those of the grant: the answer states them.
type refreshRequest struct{ *tokenRequest }

func (r *refreshRequest) GetClientID() string     { return r.ClientID }
func (*refreshRequest) SetCurrentScopes([]string) {}

// TokenRequestByRefreshToken reads without a lock and decides only what cannot
// change back: whether there is such a token and whether the grant has ended. The
// service is asked here, so that the token is unused if it cannot answer.
func (s storage) TokenRequestByRefreshToken(ctx context.Context, token string) (op.RefreshTokenRequest, error) {
	p, call := s.p, callFrom(ctx)
	var row refreshRow
	err := p.db.WithContext(ctx).Where("token_hash = ?", hash(token)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, op.ErrInvalidRefreshToken
	}
	if err != nil {
		return nil, p.fail(ctx, err)
	}
	g, err := p.liveGrant(ctx, row.GrantID)
	if err != nil {
		return nil, p.fail(ctx, err)
	}
	if g == nil {
		return nil, op.ErrInvalidRefreshToken
	}
	call.claims, err = p.claims(ctx, *g)
	if errors.Is(err, ErrDenied) {
		return nil, op.ErrInvalidRefreshToken
	}
	if err != nil {
		return nil, p.fail(ctx, err)
	}
	call.grant = g
	return &refreshRequest{p.tokenRequest(g)}, nil
}

// CreateAccessAndRefreshTokens adds a refresh token to the grant. current is the
// one that was presented, empty for a code. A token is good for one use and for
// retries within reuseWindow after it; used later, somebody has copied it, and the
// grant ends.
//
// With idle_ttl a refresh also moves the end of the grant, which is in two tables,
// each with its own Purge. The session comes first: if that fails the token is
// unused. If the transaction then fails, the next try moves both.
func (s storage) CreateAccessAndRefreshTokens(ctx context.Context, _ op.TokenRequest, current string) (string, string, time.Time, error) {
	p, call := s.p, callFrom(ctx)
	next := rand.Text() + rand.Text()
	late := false
	idle := p.idleTTL(call.grant.ClientID)
	moves, until := current != "" && idle > 0, p.time().Add(idle)
	if moves {
		err := p.sessions.Tx(ctx, func(tx auth.SessionTx) error { return tx.Extend(call.grant.ID, until) })
		if err != nil {
			return "", "", time.Time{}, p.fail(ctx, err)
		}
	}
	err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if current != "" {
			var row refreshRow
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("token_hash = ?", hash(current)).Take(&row).Error; err != nil {
				return err
			}
			switch {
			case row.UsedAt == nil:
				// The window starts now, not at arrival: the wait for the lock must not
				// use it up.
				if err := tx.Model(&refreshRow{}).Where("token_hash = ?", row.TokenHash).Update("used_at", p.time()).Error; err != nil {
					return err
				}
			case call.arrived.After(row.UsedAt.Add(reuseWindow)):
				// By arrival: a retry that came in time must not become late by waiting.
				late = true
				return nil
			}
		}
		if err := tx.Create(&refreshRow{TokenHash: hash(next), GrantID: call.grant.ID}).Error; err != nil {
			return err
		}
		if !moves {
			return nil
		}
		// A parallel refresh may have moved it further.
		return tx.Model(&grantRow{}).Where("id = ? AND expires_at < ?", call.grant.ID, until).Update("expires_at", until).Error
	})
	if err != nil {
		return "", "", time.Time{}, p.fail(ctx, err)
	}
	if late {
		if err := p.endGrant(ctx, call.grant.ID); err != nil {
			return "", "", time.Time{}, p.fail(ctx, err)
		}
		return "", "", time.Time{}, oidc.ErrInvalidGrant()
	}
	id, expires := accessToken(call)
	return id, next, expires, nil
}

// GetRefreshTokenInfo is asked at /revoke.
func (s storage) GetRefreshTokenInfo(ctx context.Context, _, token string) (userID, tokenID string, err error) {
	var row refreshRow
	err = s.p.db.WithContext(ctx).Where("token_hash = ?", hash(token)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", op.ErrInvalidRefreshToken
	}
	if err != nil {
		return "", "", s.p.fail(ctx, err)
	}
	g, err := s.p.storedGrant(ctx, row.GrantID)
	if err != nil {
		return "", "", s.p.fail(ctx, err)
	}
	if g == nil {
		return "", "", op.ErrInvalidRefreshToken
	}
	return g.UserID, g.ID + ".", nil
}
