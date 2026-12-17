// Package authz guards Gin routes with a Casbin enforcer. The service owns the
// model, the policy and where they are stored; this package only asks.
package authz

import (
	"net/http"

	"github.com/casbin/casbin/v3"
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/auth"
)

// Require lets a request through when the enforcer allows the signed-in user to
// do action on object. The request is checked as (user id, object, action), or
// as (user id, domain, object, action) when domain is not nil; the model must
// declare the same request definition. With g() in the model, name roles with a
// prefix that no user id has, such as "role:admin": a user whose id is "admin"
// would otherwise have the rights of the role admin. Without a principal the answer is 401, a
// refusal is 403, and an enforcer error is 500 and refuses too: the client
// never sees the error, c.Errors holds it for the logger. Run it after
// Verifier.Required.
func Require(e casbin.IEnforcer, domain func(c *gin.Context) string, object, action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, ok := auth.From(c.Request.Context())
		if !ok {
			api.Fail(c, api.NewError(http.StatusUnauthorized, "unauthorized"))
			return
		}
		req := []any{p.UserID}
		if domain != nil {
			req = append(req, domain(c))
		}
		allowed, err := e.Enforce(append(req, object, action)...)
		if err != nil {
			api.Fail(c, err)
			return
		}
		if !allowed {
			api.Fail(c, api.NewError(http.StatusForbidden, "forbidden"))
			return
		}
		c.Next()
	}
}
