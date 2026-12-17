// Package tenant keeps the rows of each tenant apart on one MySQL or MariaDB
// database.
//
// [Bind] puts the tenant of a request into its context, and [Guard] opens a gorm
// handle that adds the tenant to every statement on a model with a TenantID
// field. What the guard cannot scope, it refuses.
package tenant

import (
	"context"
	"errors"
	"log/slog"

	"github.com/gin-gonic/gin"

	"github.com/wordgate/qtoolkit/api"
)

var (
	// ErrNoTenant means that the context has no tenant, or one that does not fit
	// the model's tenant column.
	ErrNoTenant = errors.New("tenant: no usable tenant in the context")
	// ErrUnsafe means that the statement could reach other tenants' rows, so it
	// was not run.
	ErrUnsafe = errors.New("tenant: statement refused")
)

type key struct{}

type state struct {
	id     any
	bypass bool
}

// With binds ctx to the tenant id. It ends a [Bypass].
func With(ctx context.Context, id any) context.Context {
	return context.WithValue(ctx, key{}, state{id: id})
}

// From returns the tenant of ctx.
func From(ctx context.Context) (any, bool) {
	s, _ := ctx.Value(key{}).(state)
	return s.id, s.id != nil
}

// Bypass returns a context whose statements are not guarded, for migrations and
// reports over all tenants. It logs the reason.
func Bypass(ctx context.Context, reason string) context.Context {
	slog.InfoContext(ctx, "tenant: guard bypassed", "reason", reason)
	return context.WithValue(ctx, key{}, state{bypass: true})
}

func bypassed(ctx context.Context) bool {
	s, _ := ctx.Value(key{}).(state)
	return s.bypass
}

// Bind binds each request to the tenant that resolve returns. resolve must check
// that the signed-in user belongs to it. An error ends the request: an
// [api.Error] as it is, any other as 403.
func Bind(resolve func(c *gin.Context) (any, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := resolve(c)
		if err != nil {
			if e := (*api.Error)(nil); !errors.As(err, &e) {
				_ = c.Error(err)
				err = api.NewError(403, "You do not have access to this tenant.")
			}
			api.Fail(c, err)
			return
		}
		c.Request = c.Request.WithContext(With(c.Request.Context(), id))
	}
}
