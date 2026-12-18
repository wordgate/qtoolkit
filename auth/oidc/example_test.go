package oidc_test

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/auth/gormstore"
	"github.com/wordgate/qtoolkit/auth/oidc"
	"gorm.io/gorm"
)

type user struct {
	Name     string
	Disabled bool
}

var (
	db       *gorm.DB
	router   *gin.Engine
	findUser func(ctx context.Context, id string) (*user, error)
	render   func(c *gin.Context, page string, data any)
)

// The integration of README.md.
func ExampleNew() {
	sessions := gormstore.New(db)
	kit, err := auth.New(sessions)
	if err != nil {
		panic(err)
	}

	op, err := oidc.New(db, sessions, oidc.Users{
		// Runs before every token is issued, also on refresh.
		Tokens: func(ctx context.Context, g oidc.Grant) (oidc.TokenClaims, error) {
			u, err := findUser(ctx, g.UserID)
			if err != nil {
				return oidc.TokenClaims{}, err // 503: the program tries again
			}
			if u == nil || u.Disabled {
				return oidc.TokenClaims{}, oidc.ErrDenied
			}
			return oidc.TokenClaims{ID: map[string]any{"name": u.Name}}, nil
		},
		// Runs when a program calls /userinfo.
		UserInfo: func(ctx context.Context, g oidc.Grant) (map[string]any, error) {
			u, err := findUser(ctx, g.UserID)
			if err != nil {
				return nil, err
			}
			if u == nil || u.Disabled {
				return nil, oidc.ErrDenied
			}
			return map[string]any{"name": u.Name}, nil
		},
	})
	if err != nil {
		panic(err)
	}
	if err := op.Migrate(); err != nil {
		panic(err)
	}
	op.Mount(router) // at the root of the issuer

	approve := func(c *gin.Context) {
		to, err := op.Approve(c, c.Query("request"), nil, "pwd")
		if err != nil {
			api.Fail(c, err)
			return
		}
		c.Redirect(http.StatusSeeOther, to)
	}
	router.GET("/signin", kit.Optional(), func(c *gin.Context) {
		req, err := op.Request(c, c.Query("request"))
		switch {
		case err != nil:
			api.Fail(c, err)
		case req.Silent: // the program asked for no page at all
			approve(c)
		case req.SignIn: // nobody is signed in, or not recently enough
			render(c, "password", req) // signs in with the auth kit and comes back here
		default:
			render(c, "continue", req) // "Continue to <ClientName>?", posts /signin/approve
		}
	})
	router.POST("/signin/approve", kit.Required(), approve)

	// The service's own API, called by a program.
	router.GET("/api/cli/me", op.Required("api"), func(c *gin.Context) {
		g, _ := oidc.From(c.Request.Context())
		api.OK(c, g.UserID)
	})
}
