---
name: login
description: Use when a Go service built on qtoolkit needs its users to sign in - password login, a code by e-mail, forgotten or new password, sessions, refresh, logout, routes for signed-in users only, the current user, changing a password, adding or removing an address, signing in with a provider - or needs tests for any of these.
---

# Sign-in with the qtoolkit auth kit

The kit has the handlers, the sessions and the limits. The service supplies three functions: find an account, store a password hash, mail a code. What is on this page is enough to wire it; do not write login handlers of your own.

## 1. Modules

`go get github.com/wordgate/qtoolkit/auth@latest`, and the same for `auth/gormstore`, `db`, `mail`, `redis`. Each is a module of its own.

## 2. Configuration

Read it once in `main` (`viper.SetConfigFile`, `viper.ReadInConfig`); the modules read their own keys. Keep `parseTime=True&loc=UTC` in the DSN.

```yaml
database:
  # An existing database. Keep loc=UTC: the session store needs it.
  dsn: "YOUR_DB_USER:YOUR_DB_PASSWORD@tcp(localhost:3306)/example?charset=utf8mb4&parseTime=True&loc=UTC"

redis:
  addr: "localhost:6379"
  password: ""
  db: 0

mail:
  send_from: "login@example.com"
  smtp_host: "YOUR_SMTP_HOST"
  smtp_port: 465
  username: "YOUR_SMTP_USER"
  password: "YOUR_SMTP_PASSWORD"

auth:
  # openssl rand -base64 32
  code_secret: "YOUR_RANDOM_32_BYTES_BASE64"
  issuer: "http://localhost:8080"
  audience: "example"
  signing_key: "k1"
  keys:
    - kid: "k1"
      # openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256
      private_key: "YOUR_ES256_PRIVATE_KEY_PEM"
```

A web app on another origin also needs `auth.trusted_origins: ["https://app.example.com"]`, or its requests with cookies get a 403. CORS headers are the service's own job.

## 3. The user table

It is the service's own. It needs an ID and `PasswordHash string` with `gorm:"size:255;not null"`. Every hash comes from `auth.HashPassword` (8 to 256 characters, otherwise an error for `api.Fail`).

A user signs in with an **identity**, `auth.Identity{Type, Value}`: an e-mail address (`auth.Email`) or the subject of a provider (`"google"`, the provider's sub). With one address per user it is a column of the user; with several, or with providers, it is a table of its own with a unique key on `(type, value)`, and `findAccount` reads it. On the handle of `db`, an identity that is taken fails with `gorm.ErrDuplicatedKey`.

**Users of an older service** keep their passwords: copy their hashes into `PasswordHash` as they are. The kit reads bcrypt (`$2a$`, `$2b$`, `$2y$`) and `$pbkdf2-sha256$...` (go-crypt, passlib), and the first login with the password replaces the hash by an argon2id one through `storePassword`. Do not write code for it, and do not hash or check passwords anywhere else: an old hook that hashes the column on save would hash it twice. The column needs 97 characters or more. A code that was sent before that first login is dead. For a hash of any other kind the user sets a new password by code.

## 4. login.go

Copy it and change `access.User` to your model.

```go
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
```

With a table of identities, `findAccount` joins it, returns the identity as it is stored, and `storePassword` asks that the user still holds it (`EXISTS` on that table, in the same `UPDATE`).

## 5. In main

Order: `db.MustGet()`, `AutoMigrate` of your tables, `tenant.Guard` if rows belong to tenants, `gin.Default()`, `signIn(r, g)`, then the other routes behind `kit.Required()`. In a handler the user is `p, _ := auth.From(c.Request.Context())`, with `p.UserID` the `ID` that `findAccount` returned.

## What clients call

| Route | Body | Answer (`data`) |
|---|---|---|
| `POST /auth/login` | `{"email","password"}` | tokens; 401 |
| `POST /auth/code`, `POST /auth/password/code` | `{"email"}` | always the same, with or without an account |
| `POST /auth/code/login` | `{"email","code"}` | tokens; 422 |
| `POST /auth/password` | `{"email","code","password"}` | nothing, and all sessions end; 422 |
| `POST /auth/refresh`, `POST /auth/logout` | `{"refreshToken"}`, or the cookie | new tokens; nothing |

Tokens are `{accessToken, refreshToken, expiresIn}`; an app sends `Authorization: Bearer`. A browser adds `?cookies=1` to the two login routes and gets `HttpOnly` cookies instead.

A code is good for 10 minutes; asking again in that time mails the same one. Five wrong tries kill it. A code that was used is accepted once more within 10 seconds (a double click), so a second login with it right away is a 200, not a 422. A second new password with it is a 422, because the password has changed.

## Rules

- `findAccount` returns `nil, nil` when there is nobody, fills `ID`, `Identity` and `PasswordHash` as they are stored, and reads the primary database. The handlers ask it only for e-mail identities; the codes go to the address it returns.
- `storePassword` compares every field and writes in **one** `UPDATE`. No read before it, no transaction around a read.
- A code for another purpose is another prefix: `codes.WithPrefix("password:")`.
- `SetTrustedProxies` is `nil` without a proxy, or else the addresses of the proxies. Never leave the call out.
- Guard routes with `kit.Required()`. `kit.Verifier.Required()` accepts the tokens of ended sessions for up to 10 minutes.
- Changing a password while signed in: check the old one (`limiter.Attempt`, `auth.CheckPassword`, `limiter.Succeeded`), store the new hash, **then** `kit.RevokeUser(ctx, userID)`, and return its error.
- Adding or removing an address: follow "Adding and removing an identity" in the auth README, all eight points. Signing in with a provider: "Signing in with a provider" there.
- Any other mail that a request causes goes through `auth.SendInBackground`, with the address and the link or code as secrets.
- Other things a user can do too often: `limiter.Allow(ctx, "invite:"+userID, 20, 24*time.Hour)`.
- Run `gormstore.New(g).Purge(ctx, time.Now())` once a day, or expired sessions stay in the table.

Elsewhere: Google, Microsoft and GitHub in `auth/social`, a second factor in `auth/totp`, roles and policies in `auth/authz`, a service that only checks tokens under "Verifying service" in the auth README. The reasons for all of this are in that README too (`go list -m -f '{{.Dir}}' github.com/wordgate/qtoolkit/auth` prints its directory).

## Tests

Against a real MariaDB (`QTOOLKIT_TEST_DSN`, a user that may create databases); redis and the mail server run inside the test. The packages are `auth/authtest`, `mail/mailtest`, `crud/crudtest` and `github.com/alicebob/miniredis/v2`.

```go
// redisAddr starts a redis for this run: login limits outlive a run on a real one.
var redisAddr = sync.OnceValue(func() string {
	m, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	return m.Addr()
})
```

`service` is what `main` uses too: it connects, migrates and returns the routes.

```go
func start(t *testing.T) *app {
	gin.SetMode(gin.TestMode)
	authtest.Configure(t)
	mailtest.Configure(t)
	viper.Set("auth.trusted_origins", []string{"https://app.example.com"})
	viper.Set("database.dsn", crudtest.DSN(t))
	viper.Set("redis.addr", redisAddr())
	r, s, err := service()
	require.NoError(t, err)
	return &app{t, r, s}
}
```

```go
// code asks for a code at path and reads it from the mail.
func (a *app) code(path, login string) string {
	status, _ := a.do("", "POST", path, fmt.Sprintf(`{"email":%q}`, login))
	require.Equal(a.t, 200, status)
	return mailtest.Next(a.t, login).Code()
}
```

Connections, redis, mail server and rows last for the whole run of a package: give each test its own users and addresses, and do not close any of them in a test. The limits hold in tests as well: 5 codes an hour for an account and 20 for an IP, and every request of `httptest.NewRequest` comes from 192.0.2.1. With many tests set `req.RemoteAddr` to another address in each.
