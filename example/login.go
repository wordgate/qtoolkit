package main

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/example/internal/access"
	"gorm.io/gorm"
)

// login checks a password. An app gets the tokens in the body, a browser asks for
// cookies with ?cookies=1.
func login(kit *auth.Kit, limiter *auth.Limiter, g *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := auth.RefuseCrossSite(c); err != nil { // before anything is counted
			api.Fail(c, err)
			return
		}
		var in struct {
			Email    string `json:"email" binding:"required"`
			Password string `json:"password" binding:"required"`
		}
		if err := api.Bind(c, &in); err != nil {
			api.Fail(c, err)
			return
		}
		ctx, account := c.Request.Context(), in.Email
		var u access.User // stays empty when there is no such account
		if err := g.WithContext(ctx).Where("email = ?", in.Email).Limit(1).Find(&u).Error; err != nil {
			api.Fail(c, err)
			return
		}
		if u.ID != 0 {
			account = u.Email // the limits count the stored address, not how it was typed
		}
		if err := limiter.Attempt(ctx, account, c.ClientIP()); err != nil {
			api.Fail(c, err)
			return
		}
		// An empty hash takes as long as a wrong password.
		if ok, err := auth.CheckPassword(in.Password, u.PasswordHash); err != nil || !ok {
			api.Fail(c, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
			return
		}
		_ = limiter.Succeeded(ctx, account, c.ClientIP())
		tokens, err := kit.Login(ctx, strconv.FormatUint(u.ID, 10))
		if err != nil {
			api.Fail(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		if c.Query("cookies") == "1" {
			if err := kit.SetCookies(c, tokens); err != nil { // 403 for a request from another site
				api.Fail(c, err)
				return
			}
			api.OK(c, gin.H{"expires_in": tokens.ExpiresIn})
			return
		}
		api.OK(c, gin.H{"access_token": tokens.AccessToken, "refresh_token": tokens.RefreshToken, "expires_in": tokens.ExpiresIn})
	}
}
