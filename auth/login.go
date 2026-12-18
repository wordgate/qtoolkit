package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alexedwards/argon2id"
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

// Identity is one way a person signs in: an e-mail address (Type "email"), or the
// subject that a provider such as "google" gives. A service keeps every identity of a
// person and lets one belong to one account only, so that whoever holds it is that person.
type Identity struct{ Type, Value string }

// Email is the type of an e-mail address. The handlers sign in by it, with a password or
// a code, and mail codes to it.
const Email = "email"

// Account is what a service tells the handlers about a user. ID is what goes into the
// session and what the limits count on. Identity is the one it was found by, as it is
// stored: codes are mailed there. PasswordHash is what HashPassword returned, or a hash
// of an older service that CheckPassword can read, empty for no password.
type Account struct {
	ID           string
	Identity     Identity
	PasswordHash string
}

// FindAccount looks up the account that holds the identity, as the service's database
// matches its value. It returns nil, nil when no account holds it.
type FindAccount func(ctx context.Context, id Identity) (*Account, error)

var errBrokenAccount = errors.New("auth: FindAccount returned an account without ID, or with an identity of another type or none")

// find looks the account up by the typed address. Without one, ok is false and the account has
// only the typed identity, so that the handlers count and check for it as for any other.
func (f FindAccount) find(ctx context.Context, typed string) (a Account, ok bool, err error) {
	id := Identity{Email, typed}
	p, err := f(ctx, id)
	switch {
	case err != nil:
		return Account{}, false, err
	case p == nil:
		return Account{Identity: id}, false, nil
	case p.ID == "" || p.Identity.Type != Email || p.Identity.Value == "":
		return Account{}, false, errBrokenAccount
	}
	return *p, true, nil
}

// counted is what the limits of an account count on: its ID, so that all its identities
// share them, or for no account the typed identity.
func counted(a Account, ok bool) string {
	if ok {
		return "account " + a.ID
	}
	return a.Identity.Type + " " + a.Identity.Value
}

// begin refuses another site, then reads the body into in. After a false the answer
// has been given.
func begin(c *gin.Context, in any) bool {
	c.Header("Cache-Control", "no-store")
	err := RefuseCrossSite(c)
	if err == nil {
		err = api.Bind(c, in)
	}
	if err != nil {
		api.Fail(c, err)
	}
	return err == nil
}

// PasswordLogin is POST {"email", "password"}. In this order: refuse another site;
// read the body; look the account up; count the attempt on the account (the typed
// address when there is none); check the password, against an empty hash
// for a missing account so that it takes as long; clear the account+IP counter;
// start the session; replace a hash of an older service by an argon2id hash, with
// store. A browser asks for cookies with ?cookies=1, an app gets the tokens in the
// body. See the README for what each step is for.
func (k *Kit) PasswordLogin(limiter *Limiter, find FindAccount, store StorePassword) gin.HandlerFunc {
	refused := api.NewError(http.StatusUnauthorized, "wrong login or password")
	return func(c *gin.Context) {
		var in struct {
			Email    string `json:"email" binding:"required,max=254"`
			Password string `json:"password" binding:"required,max=256"`
		}
		if !begin(c, &in) {
			return
		}
		ctx, ip := c.Request.Context(), c.ClientIP()
		a, found, err := find.find(ctx, in.Email)
		if err != nil {
			api.Fail(c, err)
			return
		}
		if err := limiter.Attempt(ctx, counted(a, found), ip); err != nil {
			api.Fail(c, err)
			return
		}
		ok, err := CheckPassword(in.Password, a.PasswordHash)
		if err != nil { // the account has a hash of another kind: say so here, not to the client
			slog.ErrorContext(ctx, "auth: the stored password hash cannot be read", "account", a.ID)
		}
		if err != nil || !ok {
			api.Fail(c, refused)
			return
		}
		_ = limiter.Succeeded(ctx, counted(a, found), ip)
		tokens, err := k.start(ctx, find, in.Email, a, refused, func(now Account) bool { return stillOpens(in.Password, a, now) })
		if err != nil {
			api.Fail(c, err)
			return
		}
		if outdated(in.Password, a.PasswordHash) {
			replaceOldHash(ctx, store, a, in.Password)
		}
		k.answer(c, tokens)
	}
}

// stillOpens reports whether pw, which opened the account as it was, opens it now. The
// hash may have changed all the same: another login of the user replaced an old one.
// That the format is a new one says nothing, it is so after a change of the password too.
func stillOpens(pw string, was, now Account) bool {
	hash := now.PasswordHash
	now.PasswordHash = was.PasswordHash
	if now != was {
		return false
	}
	if hash == was.PasswordHash {
		return true
	}
	ok, _ := CheckPassword(pw, hash)
	return ok
}

// replaceOldHash stores an argon2id hash of pw, which opened the account as it was. It
// keeps a password of less than 8 characters: that rule is for choosing one. store
// refuses when the password changed meanwhile. If it fails the login is good all the
// same, and the next one tries again.
func replaceOldHash(ctx context.Context, store StorePassword, was Account, pw string) {
	hash, err := argon2id.CreateHash(pw, passwordParams)
	if err == nil {
		_, err = store(ctx, was, hash)
	}
	if err != nil {
		slog.ErrorContext(ctx, "auth: replacing an old password hash failed", "account", was.ID,
			"err", redact(err.Error(), was.Identity.Value, was.PasswordHash, hash))
	}
}

// start starts the session. The password or the address may have changed while it was
// being checked. A change stores the new value and then ends the sessions: a session of
// the old one that was started before RevokeUser is ended by it, and one started after it
// sees the new value here, before anything leaves the server. So start reads the account
// again after Login and ends the new session unless same accepts what it finds. It
// returns refused then, and the error of find, or of ending the session, when that fails.
func (k *Kit) start(ctx context.Context, find FindAccount, typed string, a Account, refused error, same func(now Account) bool) (Tokens, error) {
	tokens, err := k.Login(ctx, a.ID)
	if err != nil {
		return Tokens{}, err
	}
	now, ok, err := find.find(ctx, typed)
	if err == nil && ok && same(now) {
		return tokens, nil
	}
	p, verr := k.Verify(ctx, tokens.AccessToken)
	if verr == nil {
		verr = k.Revoke(ctx, p.SessionID)
	}
	switch {
	case verr != nil:
		return Tokens{}, verr
	case err != nil:
		return Tokens{}, err
	}
	return Tokens{}, refused
}

// checkCode looks the account up and checks the code for it. A missing account takes
// the same path and is then refused like a wrong code, so that 429, 503 and the time
// say nothing.
func checkCode(c *gin.Context, codes *Codes, find FindAccount, typed, code string) (Account, error) {
	ctx := c.Request.Context()
	a, ok, err := find.find(ctx, typed)
	if err != nil {
		return a, err
	}
	acct, rec := codes.slot(a, ok)
	if err := codes.check(ctx, acct, rec, c.ClientIP(), code); err != nil {
		return a, err
	}
	if !ok {
		return a, errInvalidCode()
	}
	return a, nil
}

// CodeLogin is POST {"email", "code"}, with a code of SendCode: refuse another site,
// look the account up, check the code (Codes counts the checks), start the session,
// unless the account changed meanwhile. No account answers like a wrong code.
func (k *Kit) CodeLogin(codes *Codes, find FindAccount) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in struct {
			Email string `json:"email" binding:"required,max=254"`
			Code  string `json:"code" binding:"required,max=16"`
		}
		if !begin(c, &in) {
			return
		}
		a, err := checkCode(c, codes, find, in.Email, in.Code)
		if err != nil {
			api.Fail(c, err)
			return
		}
		tokens, err := k.start(c.Request.Context(), find, in.Email, a, errInvalidCode(), func(now Account) bool { return now == a })
		if err != nil {
			api.Fail(c, err)
			return
		}
		k.answer(c, tokens)
	}
}

// StorePassword stores a password hash, of a new password or instead of an old hash, but
// only if the account is still what it was, with the identity it was found by, in one
// statement:
//
//	UPDATE users SET password_hash = ? WHERE id = ? AND password_hash = ?
//	  AND EXISTS (SELECT 1 FROM identities WHERE account_id = users.id AND type = ? AND value = ?)
//
// It reports whether that changed the row.
type StorePassword func(ctx context.Context, was Account, hash string) (stored bool, err error)

// SetPassword is POST {"email", "code", "password"}, with a code of SendCode: refuse
// another site; read the body, and refuse a password that is too short before the code
// is spent on it; look the account up and check the code; store the password, unless
// the account changed meanwhile; end every session of the user. It starts none: the
// client signs in with the new password. No account answers like a wrong code.
//
// After a 500 or 503 the password may be stored and the old sessions may be alive.
// Setting the password once more, with a new code, ends them.
func (k *Kit) SetPassword(codes *Codes, find FindAccount, store StorePassword) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in struct {
			Email    string `json:"email" binding:"required,max=254"`
			Code     string `json:"code" binding:"required,max=16"`
			Password string `json:"password" binding:"required"`
		}
		if !begin(c, &in) {
			return
		}
		if err := validPassword(in.Password); err != nil {
			api.Fail(c, err)
			return
		}
		a, err := checkCode(c, codes, find, in.Email, in.Code)
		if err != nil {
			api.Fail(c, err)
			return
		}
		hash, err := HashPassword(in.Password)
		if err != nil {
			api.Fail(c, err)
			return
		}
		// A client that hangs up here must not leave the old sessions behind.
		ctx := context.WithoutCancel(c.Request.Context())
		stored, err := store(ctx, a, hash)
		if err == nil && !stored {
			api.Fail(c, errInvalidCode())
			return
		}
		// Also after an error: the password may be stored all the same (a lost connection).
		revoked := k.RevokeUser(ctx, a.ID)
		if revoked != nil {
			_ = c.Error(revoked)
			revoked = errSessionStore
		}
		if err == nil {
			err = revoked
		}
		if err != nil {
			api.Fail(c, err)
			return
		}
		api.OK(c, nil)
	}
}

// SendCode is POST {"email"}: refuse another site, look the account up, issue a
// code and mail it to the address the account was found by, as it is stored. The answer
// is the same with and without an account. The mail goes out with SendInBackground, so that sending
// takes no part in the answer's timing. The code is for CodeLogin or SetPassword with
// the same Codes, and for the account as it is now.
func SendCode(codes *Codes, find FindAccount, mail func(ctx context.Context, to Account, code string) error) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in struct {
			Email string `json:"email" binding:"required,max=254"`
		}
		if !begin(c, &in) {
			return
		}
		ctx := c.Request.Context()
		a, ok, err := find.find(ctx, in.Email)
		if err != nil {
			api.Fail(c, err)
			return
		}
		// A missing account takes the same path: the issue counts, and its code is thrown
		// away, so that 429, 503 and the time say nothing.
		acct, rec := codes.slot(a, ok)
		code, err := codes.issue(ctx, acct, rec, c.ClientIP())
		if err != nil {
			api.Fail(c, err)
			return
		}
		if ok {
			SendInBackground(ctx, func(ctx context.Context) error { return mail(ctx, a, code) },
				a.Identity.Value, a.PasswordHash, code)
		}
		api.OK(c, nil)
	}
}

// SendInBackground runs send, which mails something, and returns at once: sending
// inside a request takes time that tells whether there was anybody to mail. send gets
// a context that outlives the request and ends after 30 seconds. An error or a panic
// is logged with slog, with each of the secrets (the address, a code, a link) replaced
// where it appears in the text.
func SendInBackground(ctx context.Context, send func(ctx context.Context) error, secrets ...string) {
	ctx = context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(ctx, "auth: sending a mail panicked", "panic", redact(fmt.Sprint(r), secrets...))
			}
		}()
		if err := send(ctx); err != nil {
			slog.ErrorContext(ctx, "auth: sending a mail failed", "err", redact(err.Error(), secrets...))
		}
	}()
}

// redact replaces each secret in s, whatever the ASCII case, with "[redacted]". Mail
// servers repeat the address in their errors, and a template error may hold the code. The
// longest goes first: a short login inside a hash would break it up, and the rest of the
// hash would stay.
func redact(s string, secrets ...string) string {
	byLength := slices.SortedFunc(slices.Values(secrets), func(a, b string) int { return len(b) - len(a) })
	for _, secret := range byLength {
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
