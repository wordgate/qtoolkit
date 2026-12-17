package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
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
		ok, err := CheckPassword(in.Password, hash)
		if err != nil { // the account has a hash of another kind: say so here, not to the client
			slog.ErrorContext(ctx, "auth: the stored password hash is not an argon2id hash", "account", a.ID)
		}
		if err != nil || !ok {
			api.Fail(c, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
			return
		}
		_ = limiter.Succeeded(ctx, account, ip)
		k.start(c, find, in.Email, a, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
	}
}

// start starts the session and answers: cookies for ?cookies=1, else the tokens in
// the body. The password or the address may have changed while it was being checked. A
// change stores the new value and then ends the sessions: a session of the old one that
// was started before RevokeUser is ended by it, and one started after it sees the new
// value in stillSame, before anything leaves the server. The answer is then refused.
func (k *Kit) start(c *gin.Context, find FindAccount, email string, a *Account, refused error) {
	ctx := c.Request.Context()
	tokens, err := k.Login(ctx, a.ID)
	if err == nil {
		err = k.stillSame(ctx, find, email, a, tokens, refused)
	}
	if err != nil {
		api.Fail(c, err)
		return
	}
	k.answer(c, tokens)
}

// stillSame reads the account again after Login and ends the new session unless ID,
// address and password hash are the same. It returns refused when they are not and
// the error of find, or of ending the session, when that fails.
func (k *Kit) stillSame(ctx context.Context, find FindAccount, email string, was *Account, tokens Tokens, refused error) error {
	now, err := find.find(ctx, email)
	if err == nil && now != nil && *now == *was {
		return nil
	}
	p, verr := k.Verify(ctx, tokens.AccessToken)
	if verr == nil {
		verr = k.Revoke(ctx, p.SessionID)
	}
	switch {
	case verr != nil:
		return verr
	case err != nil:
		return err
	}
	return refused
}

// CodeLogin is POST {"email", "code"}: refuse another site, look the account up,
// check the code for the stored address (Codes counts the checks), start the
// session, unless the account changed meanwhile. No account answers like a wrong code.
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
		// A missing account takes the same path with the typed address, so that 429, 503
		// and the time say nothing. A code may exist for it (a sign-up): it is not accepted.
		account := in.Email
		if a != nil {
			account = a.Email
		}
		if err := codes.Check(ctx, account, in.Code); err != nil {
			api.Fail(c, err)
			return
		}
		if a == nil {
			api.Fail(c, errInvalidCode())
			return
		}
		k.start(c, find, in.Email, a, errInvalidCode())
	}
}

// SendCode is POST {"email"}: refuse another site, look the account up, issue a
// code for the stored address and mail it there. The answer is the same with and
// without an account. The mail is sent in the background, so that sending takes no
// part in the answer's timing; mail gets a context that outlives the request. A
// panic or an error in mail is logged with slog, with the address and the code
// replaced where they appear in the text.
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
		// A missing account takes the same path with the typed address: Issue counts, and
		// its code is thrown away, so that 429, 503 and the time say nothing.
		email := in.Email
		if a != nil {
			email = a.Email
		}
		code, err := codes.Issue(ctx, email, c.ClientIP())
		if err != nil {
			api.Fail(c, err)
			return
		}
		if a != nil {
			go sendMail(context.WithoutCancel(ctx), mail, email, code)
		}
		api.OK(c, nil)
	}
}

func sendMail(ctx context.Context, mail func(context.Context, string, string) error, to, code string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "auth: sending a login code panicked", "panic", redact(fmt.Sprint(r), to, code))
		}
	}()
	if err := mail(ctx, to, code); err != nil {
		slog.ErrorContext(ctx, "auth: sending a login code failed", "err", redact(err.Error(), to, code))
	}
}

// redact replaces each secret in s, whatever the ASCII case, with "[redacted]". Mail
// servers repeat the address in their errors, and a template error may hold the code.
func redact(s string, secrets ...string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		secret = asciiLower(secret)
		for i := 0; ; {
			j := strings.Index(asciiLower(s)[i:], secret)
			if j < 0 {
				break
			}
			s = s[:i+j] + "[redacted]" + s[i+j+len(secret):]
			i += j + len("[redacted]")
		}
	}
	return s
}

// answer sends the tokens. SetCookies refuses another site once more.
func (k *Kit) answer(c *gin.Context, tokens Tokens) {
	if c.Query("cookies") == "1" {
		if err := k.SetCookies(c, tokens); err != nil {
			api.Fail(c, err)
			return
		}
		api.OK(c, gin.H{"expiresIn": tokens.ExpiresIn})
		return
	}
	api.OK(c, gin.H{"accessToken": tokens.AccessToken, "refreshToken": tokens.RefreshToken, "expiresIn": tokens.ExpiresIn})
}
