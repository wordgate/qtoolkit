package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

// Account is what a service tells the login handlers about a user: ID is what goes
// into the session, Email is the stored address that limits and codes count and
// codes are mailed to, PasswordHash is an argon2id hash (empty for no password).
type Account struct{ ID, Email, PasswordHash string }

// FindAccount looks a user up by the address that was typed, as the service's
// database matches it. It returns nil, nil when there is no such account.
type FindAccount func(ctx context.Context, email string) (*Account, error)

var errBrokenAccount = errors.New("auth: FindAccount returned an account without ID or Email")

// find looks the account up. A nil account is not an error.
func (f FindAccount) find(ctx context.Context, email string) (*Account, error) {
	a, err := f(ctx, email)
	if err == nil && a != nil && (a.ID == "" || a.Email == "") {
		return nil, errBrokenAccount
	}
	return a, err
}

// PasswordLogin is POST {"email", "password"}. In this order: refuse another site;
// read the body; look the account up; count the attempt on the stored address (the
// typed one when there is no account); check the password, against an empty hash
// for a missing account so that it takes as long; clear the account+IP counter;
// start the session. A browser asks for cookies with ?cookies=1, an app gets the
// tokens in the body. See the README for what each step is for.
func (k *Kit) PasswordLogin(limiter *Limiter, find FindAccount) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if err := RefuseCrossSite(c); err != nil {
			api.Fail(c, err)
			return
		}
		var in struct {
			Email    string `json:"email" binding:"required,max=254"`
			Password string `json:"password" binding:"required,max=256"`
		}
		if err := api.Bind(c, &in); err != nil {
			api.Fail(c, err)
			return
		}
		ctx, ip := c.Request.Context(), c.ClientIP()
		a, err := find.find(ctx, in.Email)
		if err != nil {
			api.Fail(c, err)
			return
		}
		account, hash := in.Email, ""
		if a != nil {
			account, hash = a.Email, a.PasswordHash
		}
		if err := limiter.Attempt(ctx, account, ip); err != nil {
			api.Fail(c, err)
			return
		}
		if ok, err := CheckPassword(in.Password, hash); err != nil || !ok {
			api.Fail(c, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
			return
		}
		_ = limiter.Succeeded(ctx, account, ip)
		k.start(c, a.ID)
	}
}

// CodeLogin is POST {"email", "code"}: refuse another site, look the account up,
// check the code for the stored address (Codes counts the checks), start the
// session. No account answers like a wrong code.
func (k *Kit) CodeLogin(codes *Codes, find FindAccount) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if err := RefuseCrossSite(c); err != nil {
			api.Fail(c, err)
			return
		}
		var in struct {
			Email string `json:"email" binding:"required,max=254"`
			Code  string `json:"code" binding:"required,max=16"`
		}
		if err := api.Bind(c, &in); err != nil {
			api.Fail(c, err)
			return
		}
		ctx := c.Request.Context()
		a, err := find.find(ctx, in.Email)
		if err != nil {
			api.Fail(c, err)
			return
		}
		if a == nil {
			api.Fail(c, errInvalidCode())
			return
		}
		if err := codes.Check(ctx, a.Email, in.Code); err != nil {
			api.Fail(c, err)
			return
		}
		k.start(c, a.ID)
	}
}

// SendCode is POST {"email"}: refuse another site, look the account up, issue a
// code for the stored address and mail it there. The answer is the same with and
// without an account. The mail is sent in the background, so that sending takes no
// part in the answer's timing; mail gets a context that outlives the request. A
// panic or an error in mail is logged with slog; the kit adds neither address nor code,
// but the text of the error is logged as it is.
func SendCode(codes *Codes, find FindAccount, mail func(ctx context.Context, to, code string) error) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if err := RefuseCrossSite(c); err != nil {
			api.Fail(c, err)
			return
		}
		var in struct {
			Email string `json:"email" binding:"required,max=254"`
		}
		if err := api.Bind(c, &in); err != nil {
			api.Fail(c, err)
			return
		}
		ctx := c.Request.Context()
		a, err := find.find(ctx, in.Email)
		if err != nil {
			api.Fail(c, err)
			return
		}
		if a != nil {
			code, err := codes.Issue(ctx, a.Email, c.ClientIP())
			if err != nil {
				api.Fail(c, err)
				return
			}
			go sendMail(context.WithoutCancel(ctx), mail, a.Email, code)
		}
		api.OK(c, nil)
	}
}

func sendMail(ctx context.Context, mail func(context.Context, string, string) error, to, code string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "auth: sending a login code panicked", "panic", fmt.Sprint(r))
		}
	}()
	if err := mail(ctx, to, code); err != nil {
		slog.ErrorContext(ctx, "auth: sending a login code failed", "err", err)
	}
}

// start starts the session and answers: cookies for ?cookies=1, else the tokens in
// the body. SetCookies refuses another site once more.
func (k *Kit) start(c *gin.Context, userID string) {
	tokens, err := k.Login(c.Request.Context(), userID)
	if err != nil {
		api.Fail(c, err)
		return
	}
	if c.Query("cookies") == "1" {
		if err := k.SetCookies(c, tokens); err != nil {
			api.Fail(c, err)
			return
		}
		api.OK(c, gin.H{"expires_in": tokens.ExpiresIn})
		return
	}
	api.OK(c, gin.H{"access_token": tokens.AccessToken, "refresh_token": tokens.RefreshToken, "expires_in": tokens.ExpiresIn})
}
