package oidc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// spec/DeviceCode.tla checks the steps of a poll. Change it with this file.

// The states of a device code.
const (
	devicePending  = "pending"
	deviceApproved = "approved"
	deviceDenied   = "denied"
	deviceUsed     = "used"
)

// plainUserCode is what the person typed, without what they may add or leave out.
func plainUserCode(s string) string {
	return strings.ToUpper(strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == ' ' || r == '\t' }), ""))
}

// refused makes the front answer with e, whatever the library makes of it.
func refused(ctx context.Context, e *oidc.Error) error {
	callFrom(ctx).err = e
	return e
}

func (s storage) StoreDeviceAuthorization(ctx context.Context, clientID, deviceCode, userCode string, _ time.Time, scopes []string) error {
	granted := s.p.clients[clientID].grant(scopes)
	if !slices.Contains(granted, oidc.ScopeOpenID) {
		return refused(ctx, oidc.ErrInvalidScope().WithDescription("the scope openid is missing"))
	}
	now := callFrom(ctx).arrived
	err := s.p.db.WithContext(ctx).Create(&deviceRow{DeviceCodeHash: hash(deviceCode), UserCode: plainUserCode(userCode),
		ClientID: clientID, Scopes: granted, CreatedAt: now, ExpiresAt: now.Add(deviceTTL), State: devicePending}).Error
	if err != nil {
		return s.p.fail(ctx, err)
	}
	return nil
}

// poll decides what a poll that arrived at the given time gets; nil means tokens.
func (d *deviceRow) poll(arrived time.Time) *oidc.Error {
	switch {
	case d.LastPolledAt != nil && arrived.Before(d.LastPolledAt.Add(devicePoll)):
		return oidc.ErrSlowDown()
	case !arrived.Before(d.ExpiresAt):
		return oidc.ErrExpiredDeviceCode()
	case d.State == devicePending:
		return oidc.ErrAuthorizationPending()
	case d.State != deviceApproved:
		return oidc.ErrAccessDenied()
	}
	return nil
}

// GetDeviceAuthorizatonState answers a poll. The library issues tokens for every
// state that is done, as often as it is asked, so the code is spent here.
func (s storage) GetDeviceAuthorizatonState(ctx context.Context, clientID, deviceCode string) (*op.DeviceAuthorizationState, error) {
	p, call := s.p, callFrom(ctx)
	var row deviceRow
	err := p.db.WithContext(ctx).Where("device_code_hash = ? AND client_id = ?", hash(deviceCode), clientID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, refused(ctx, oidc.ErrAccessDenied())
	}
	if err != nil {
		return nil, p.fail(ctx, err)
	}
	// The service is asked before the code is spent, and only for a poll that would
	// get tokens.
	var g *Grant
	if row.poll(call.arrived) == nil {
		if g, err = p.liveGrant(ctx, *row.GrantID); err != nil {
			return nil, p.fail(ctx, err)
		}
		if g == nil {
			return nil, refused(ctx, oidc.ErrAccessDenied())
		}
		call.claims, err = p.claims(ctx, *g)
		if errors.Is(err, ErrDenied) {
			return nil, refused(ctx, oidc.ErrAccessDenied())
		}
		if err != nil {
			return nil, p.fail(ctx, err)
		}
	}
	answer, err := p.takeDevice(ctx, row.DeviceCodeHash, g != nil)
	if err != nil {
		return nil, p.fail(ctx, err)
	}
	if answer != nil {
		return nil, refused(ctx, answer)
	}
	call.grant = g
	return &op.DeviceAuthorizationState{ClientID: g.ClientID, Audience: p.audience(g.ClientID), Scopes: g.Scopes,
		Expires: row.ExpiresAt, Done: true, Subject: g.UserID, AMR: g.AMR, AuthTime: g.AuthTime}, nil
}

// takeDevice decides again on the locked row and records the poll. ready says that
// the service has been asked.
func (p *Provider) takeDevice(ctx context.Context, codeHash []byte, ready bool) (answer *oidc.Error, err error) {
	arrived := callFrom(ctx).arrived
	err = p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row deviceRow
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("device_code_hash = ?", codeHash).Take(&row).Error; err != nil {
			return err
		}
		change := map[string]any{"last_polled_at": arrived}
		if answer = row.poll(arrived); answer == nil {
			if !ready { // approved a moment ago: the next poll gets the tokens
				answer = oidc.ErrAuthorizationPending()
				return nil
			}
			change["state"] = deviceUsed
		} else if answer.ErrorType == oidc.SlowDown {
			return nil // a poll that came too early does not count
		}
		return tx.Model(&deviceRow{}).Where("device_code_hash = ?", codeHash).Updates(change).Error
	})
	return answer, err
}

// loadDevice finds the code that a person typed, as long as it has no answer.
func (p *Provider) loadDevice(ctx context.Context, userCode string) (*deviceRow, error) {
	var row deviceRow
	err := p.db.WithContext(ctx).Where("user_code = ?", plainUserCode(userCode)).Take(&row).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return nil, errUnknownRequest
	case err != nil:
		return nil, err
	case !p.time().Before(row.ExpiresAt):
		return nil, errExpired
	case row.State != devicePending:
		return nil, errAnswered
	}
	return &row, nil
}

// openDevice selects the code as long as it has no answer.
func (p *Provider) openDevice(tx *gorm.DB, row *deviceRow) *gorm.DB {
	return tx.Model(&deviceRow{}).Where("device_code_hash = ? AND state = ? AND expires_at > ?", row.DeviceCodeHash, devicePending, p.time())
}

// Device is what the page for device codes needs to know.
type Device struct {
	ClientID, ClientName string
	// Scopes are those the program will get.
	Scopes []string
}

// Device returns the program that shows the user code. The code may be typed in
// lower case and without the dash. The error is for api.Fail: 404, 410 after 10
// minutes, 409 once answered.
//
// Show the program's name and ask before ApproveDevice, also if the code came with
// the address: somebody else may have sent the link. A user code is short, so limit
// how often a person may try one.
func (p *Provider) Device(c *gin.Context, userCode string) (Device, error) {
	row, err := p.loadDevice(c.Request.Context(), userCode)
	if err != nil {
		return Device{}, err
	}
	return Device{ClientID: row.ClientID, ClientName: p.name(row.ClientID), Scopes: row.Scopes}, nil
}

// ApproveDevice gives the program that shows the user code what it asked for, as
// Approve does. The errors are those of Device, 401 without a session of the auth
// kit, and 403 if Users.Tokens denies it.
func (p *Provider) ApproveDevice(c *gin.Context, userCode string, amr ...string) error {
	ctx := c.Request.Context()
	row, err := p.loadDevice(ctx, userCode)
	if err != nil {
		return err
	}
	s, err := p.session(c)
	if err != nil {
		return err
	}
	if s == nil {
		return errSignIn
	}
	g := Grant{ClientID: row.ClientID, Scopes: row.Scopes, AMR: amr}
	return p.createGrant(ctx, s, g, func(tx *gorm.DB, grantID string) (bool, error) {
		done := p.openDevice(tx, row).Updates(map[string]any{"state": deviceApproved, "grant_id": grantID})
		return done.RowsAffected == 1, done.Error
	})
}

// DenyDevice refuses the program that shows the user code. Errors are as from Device.
func (p *Provider) DenyDevice(c *gin.Context, userCode string) error {
	ctx := c.Request.Context()
	row, err := p.loadDevice(ctx, userCode)
	if err != nil {
		return err
	}
	done := p.openDevice(p.db.WithContext(ctx), row).Update("state", deviceDenied)
	if done.Error == nil && done.RowsAffected == 0 {
		return errAnswered
	}
	return done.Error
}
