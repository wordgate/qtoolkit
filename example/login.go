package main

import (
	"context"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/auth/gormstore"
	"github.com/wordgate/qtoolkit/example/internal/access"
	"github.com/wordgate/qtoolkit/mail"
	"github.com/wordgate/qtoolkit/redis"
	"gorm.io/gorm"
)

// signIn mounts everything about signing in on r and returns the kit, whose Required
// guards the other routes. g is the handle of package db.
func signIn(r *gin.Engine, g *gorm.DB) (*auth.Kit, error) {
	store := gormstore.New(g)
	if err := store.Migrate(); err != nil {
		return nil, err
	}
	kit, err := auth.New(store)
	if err != nil {
		return nil, err
	}
	codes, err := auth.NewCodes(redis.Client())
	if err != nil {
		return nil, err
	}
	if err := mail.Config("mail").Check(); err != nil { // missing settings show now, not with the first code
		return nil, err
	}
	// Behind a load balancer, list its addresses here. Gin's default believes every
	// X-Forwarded-For, and a made-up address gets around the login limits.
	if err := r.SetTrustedProxies(nil); err != nil {
		return nil, err
	}

	kit.Mount(r) // POST /auth/refresh, POST /auth/logout, GET /.well-known/jwks.json
	find, limiter := findAccount(g), auth.NewLimiter(redis.Client())
	r.POST("/auth/login", kit.PasswordLogin(limiter, find, storePassword(g)))
	r.POST("/auth/code", auth.SendCode(codes, find, mailCode("Your login code")))
	r.POST("/auth/code/login", kit.CodeLogin(codes, find))
	resets := codes.WithPrefix("password:") // a login code sets no password
	r.POST("/auth/password/code", auth.SendCode(resets, find, mailCode("Your code for a new password")))
	r.POST("/auth/password", kit.SetPassword(resets, find, storePassword(g)))
	return kit, nil
}

// findAccount, storePassword and mailCode are the service's part: the kit's handlers
// do the rest.
func findAccount(g *gorm.DB) auth.FindAccount {
	return func(ctx context.Context, id auth.Identity) (*auth.Account, error) {
		var u access.User
		if id.Type != auth.Email {
			return nil, nil
		}
		// here a user has one address, in its row; with several, they are rows of their own
		if err := g.WithContext(ctx).Where("email = ?", id.Value).Limit(1).Find(&u).Error; err != nil || u.ID == 0 {
			return nil, err
		}
		return &auth.Account{ID: strconv.FormatUint(u.ID, 10), Identity: auth.Identity{Type: auth.Email, Value: u.Email}, PasswordHash: u.PasswordHash}, nil
	}
}

// storePassword compares and stores in one statement, so that nothing can change in between.
func storePassword(g *gorm.DB) auth.StorePassword {
	return func(ctx context.Context, was auth.Account, hash string) (bool, error) {
		res := g.WithContext(ctx).Model(&access.User{}).
			Where("id = ? AND email = ? AND password_hash = ?", was.ID, was.Identity.Value, was.PasswordHash).
			Update("password_hash", hash)
		return res.RowsAffected == 1, res.Error
	}
}

func mailCode(subject string) func(ctx context.Context, to auth.Account, code string) error {
	return func(ctx context.Context, to auth.Account, code string) error {
		return mail.Send(ctx, &mail.Message{To: to.Identity.Value, Subject: subject, Body: "Your code is " + code + ". It is good for 10 minutes."})
	}
}
