# auth

One auth kit for all services: passwords, e-mail codes, rotating sessions, access tokens, login limits and Gin
middleware. Social login, TOTP and Casbin are separate modules (`auth/social`, `auth/totp`, `auth/authz`), and the
MariaDB session store is `auth/gormstore`.

An issuing service signs short access tokens (JWT, ES256) and keeps sessions behind a `SessionStore`. Other services
only verify, with the issuer's JWKS. Configuration is read from viper under `auth.*`: see `auth_config.yml`.
`example/main.go` is a small service that uses all of this: `go run ./example`.

## Issuing service

```go
kit, err := auth.New(store)               // auth.keys and auth.signing_key are required
kit.Mount(r)                              // POST /auth/refresh, POST /auth/logout, GET /.well-known/jwks.json

tokens, err := kit.Login(ctx, userID)     // after the service has checked the password; auth.MFA() after a second factor
kit.SetCookies(c, tokens)                 // a browser; an app puts tokens in the response body
kit.Revoke(ctx, sessionID); kit.RevokeUser(ctx, userID)

r.GET("/api/x", kit.Required(), handler)  // a valid access token
r.GET("/api/y", kit.Required(), kit.RequireLive(), handler) // and a session the store still knows
```

`Kit` embeds `*Verifier`, so it has `Required`, `Optional` and `Verify` too.

### Signing in

`Login` starts a session for a user the service has already authenticated. How the user proves who they are is the
service's business; the kit has the pieces for the usual ways. `users` below stands for your own user store, and
`limiter` and `codes` for `auth.NewLimiter(rdb)` and `auth.NewCodes(rdb)` (a go-redis client; `codes` also needs
`auth.code_secret`).

**The account is the stored address, not what the user typed.** Look the user up first and pass `u.Email` to `Limiter` and
`Codes`, and mail codes there. The kit folds only ASCII case and spaces; a database collation folds much more (`é` = `e`).
With the typed address, someone who owns a look-alike domain gets a code by mail, and the lookup then finds the real user.

**Tell Gin who your proxies are.** The limits count by `c.ClientIP()`, and Gin by default believes every
`X-Forwarded-For`: whoever makes up a new address for each request gets around them. Call `r.SetTrustedProxies(nil)`
without a proxy in front, or with the addresses of your load balancer.

**Password.** Count the attempt first, check the password, clear the counter on success. A missing account is checked
against an empty hash, so that it takes as long as a wrong password:

```go
func loginPassword(c *gin.Context) {
	ctx, email, pw := c.Request.Context(), c.PostForm("email"), c.PostForm("password")
	u, err := users.ByEmail(ctx, email) // nil when there is no such account
	if err != nil {
		api.Fail(c, err)
		return
	}
	hash := ""
	if u != nil {
		email, hash = u.Email, u.PasswordHash
	}
	if err := limiter.Attempt(ctx, email, c.ClientIP()); err != nil { // 429, or 503 when redis is down
		api.Fail(c, err)
		return
	}
	ok, err := auth.CheckPassword(pw, hash)
	if err != nil || u == nil || !ok {
		api.Fail(c, api.NewError(http.StatusUnauthorized, "wrong e-mail or password"))
		return
	}
	_ = limiter.Succeeded(ctx, email, c.ClientIP()) // clears only the account+IP counter
	tokens, err := kit.Login(ctx, u.ID)
	if err != nil {
		api.Fail(c, err)
		return
	}
	kit.SetCookies(c, tokens)
}
```

**E-mail code.** `Issue` returns the code and the service mails it (template, language and sender differ per service).
The account is any string, so a service with several brands passes `"brand:" + email`:

```go
func sendCode(c *gin.Context) {
	ctx := c.Request.Context()
	u, err := users.ByEmail(ctx, c.PostForm("email"))
	if err != nil {
		api.Fail(c, err)
		return
	}
	if u != nil {
		code, err := codes.Issue(ctx, "myapp:"+u.Email, c.ClientIP())
		if err != nil { // 429, or 503 when redis is down
			api.Fail(c, err)
			return
		}
		mail(u.Email, code)
	}
	api.OK(c, nil) // the same answer without an account; only a 429 can tell
}

func loginCode(c *gin.Context) {
	ctx := c.Request.Context()
	u, err := users.ByEmail(ctx, c.PostForm("email"))
	if err != nil {
		api.Fail(c, err)
		return
	}
	if u == nil {
		api.Fail(c, api.Invalid("code", "invalid")) // what Check answers for a wrong code
		return
	}
	if err := codes.Check(ctx, "myapp:"+u.Email, c.PostForm("code")); err != nil { // 422, 429 or 503
		api.Fail(c, err)
		return
	}
	tokens, err := kit.Login(ctx, u.ID)
	if err != nil {
		api.Fail(c, err)
		return
	}
	kit.SetCookies(c, tokens)
}
```

- To sign up with a code there is no stored address yet: issue and check for the typed one, store exactly that one, and
  refuse it if the lookup finds an account.
- A code is six digits and valid for 10 minutes. Issuing again within that time returns **the same code** (a delayed
  first mail stays usable) with a fresh 10 minutes, and does not reset the wrong attempts. A code that was used or killed
  is gone; the next `Issue` makes a new one.
- **Five wrong checks kill a code**, even the right one afterwards. A code that was just used is accepted once more
  within 10 seconds (double click, lost response).
- A wrong, expired, killed or never issued code is the same 422, so the answer says nothing about the cause. Redis holds
  a random nonce, not the code, so a redis dump gives no codes.
- Limits: per account 5 issues an hour, 10 checks per 15 minutes and 30 checks a day; per IP 20 issues an hour.
- **Known cost:** anyone can use up a stranger's limits by asking for codes or guessing for their address, which blocks
  e-mail login for that address for up to a day. Other ways of signing in are not affected.

**Changing a password.** Store the new password first, then end the other sessions. In the other order a login with the
old password can still start a session in between, and it would survive:

```go
func changePassword(ctx context.Context, userID, newPassword string) error {
	hash, err := auth.HashPassword(newPassword) // 8 to 256 characters, else a 422
	if err != nil {
		return err
	}
	if err := users.SetPasswordHash(ctx, userID, hash); err != nil { // first
		return err
	}
	return kit.RevokeUser(ctx, userID) // then: every session of the user ends, access tokens within access_ttl
}
```

An error from `RevokeUser` means that the old sessions are still alive, so never ignore it: report it or try again.
Call `kit.Login` afterwards if the user should stay signed in on this device. `RequireLive` makes the end immediate.

## Verifying service

```go
v, err := auth.NewVerifier()              // auth.jwks_url, auth.issuer and auth.audience
r.GET("/api/x", v.Required(), func(c *gin.Context) {
    p, _ := auth.From(c.Request.Context()) // Principal{UserID, SessionID, MFA, AuthTime}
})
```

- `Required`: 401 without a valid token. `Optional`: no token is a guest, a bad token is still 401.
- `RequireMFA(maxAge)` after one of them: 403 unless the session has MFA and it was proven within `maxAge`.
- If the keys cannot be fetched the answer is 503, not 401: the token may be fine.
- The principal is in the request context, so services, GORM hooks and `tenant.Bind` can read it with `auth.From`.

## Browsers and apps

- **Apps** send `Authorization: Bearer <access token>` and keep the refresh token themselves: `POST /auth/refresh` with
  `{"refresh_token": "..."}` returns `{access_token, refresh_token, expires_in}` in the body.
- **Browsers** get `HttpOnly`, `Secure`, `SameSite=Lax`, `Path=/` cookies from `SetCookies`. The names are
  `__Host-auth_access` and `__Host-auth_refresh`: the browser then refuses a cookie that a sibling subdomain sets, but
  it requires `Path=/` and no `Domain`. With `auth.cookie_domain` set (to share the login between subdomains) the names
  are `auth_access` and `auth_refresh` and the cookies carry that domain. `POST /auth/refresh` with the cookie returns
  new cookies and nothing else: the tokens are not in the body.
- With an `Authorization` header the cookie is ignored. A request that authenticates with a cookie passes
  `http.CrossOriginProtection`: a state-changing request from another site gets 403, unless its origin is in
  `auth.trusted_origins`. Bearer requests need no such check.
- **Your login route** calls `SetCookies`, so it must refuse requests from other sites too, or a form on another site
  can sign the visitor in to the attacker's account (Gin's `ShouldBindJSON` does not insist on a JSON content type). The
  standard library does it: `cop := http.NewCrossOriginProtection()` once, `if err := cop.Check(c.Request); err != nil`
  → 403 at the top of the handler. See `example/main.go`.
- `/auth/refresh` and `/auth/logout` do this themselves, also for a request without cookies: a refresh token in a JSON
  body or a bearer token marks an app, which another site cannot imitate.
- The refresh cookie travels on every request to the site (`Path=/` is required by `__Host-`). It is `HttpOnly` and
  rotated on every use.
- Refresh and logout answer `Cache-Control: no-store`. A refresh that fails with 401 clears the cookies; one that fails
  because the session store is down (503) does not, so that a database hiccup does not sign anyone out. Logout always
  succeeds when there is nothing to end, clears the cookies, and ends the session from the refresh token alone when the
  access token has expired. If the store fails, logout answers 503 and keeps the cookies, so the user can try again.
- A revoked session's access token works until it expires, at most `access_ttl` (10 minutes), except behind
  `RequireLive`, which reads the store on every request.

## Refresh tokens

A refresh token works once. A retry within 10 seconds after its first use (the response was lost, two tabs) gets a new
token; used later, it revokes the whole session.

Sessions are never deleted by themselves: run `gormstore`'s `Purge(ctx, before)` from a job now and then. It deletes the
sessions that expired before `before`. The server's `binlog_format` must not be `STATEMENT` (MariaDB's default, `MIXED`,
is fine): Purge runs at READ COMMITTED, and MariaDB refuses such writes with statement-based logging.

## Key rotation

Keys are ES256. `auth.keys` lists every key that may still verify; `auth.signing_key` names the one that signs. Verifying
services with `auth.jwks_url` fetch the list from `/.well-known/jwks.json`.

**Planned rotation.** Three deployments, each finished on every instance before the next starts:

1. Add the new key to `keys`. Verifying services learn it when they first see a token with its `kid`.
2. Switch `signing_key` to the new key. Nobody is signed out.
3. After `access_ttl` has passed, remove the old key.

Switching `signing_key` in the same deployment that adds the key breaks users during the rolling deployment (an instance
that does not know the key yet gets tokens signed with it); removing the old key early rejects tokens that are still
valid.

**A leaked key.** Do not wait. Deploy at once without the leaked key (if it was the signing key, add a new one and set
`signing_key` to it in the same deployment). Every access token signed with the leaked key stops verifying; users stay
signed in, because their session and refresh token are not affected, and get a new access token with their next refresh.
Then **restart every service that verifies through `jwks_url`.** The verifier tries its cached keys first and fetches the
list again only for a token that they do not verify, so a running service goes on accepting tokens signed with the
leaked key until it is restarted. Services with `auth.keys` pick the change up with their next deployment. Where a
revoked session must not work either, put `RequireLive` on the route.

## Models

TLA+ models of the parts where requests race. TLC tries every order of the modelled steps at
the small sizes in the `.matrix` file; the `.mutations` file lists bugs that the properties
must catch. A model is a description by hand, not the code: its header says what it assumes and
leaves out. Change the model with the code, then run both commands.

| Model | What it checks |
|---|---|
| `spec/RefreshSession` | No refresh succeeds after a revoke. A used token that arrives later than the window ends the session; one that arrives in time gets a working token, even if it waits for the lock. A token is used for the first time once. |
| `spec/EmailCode` | A code gets at most 5 wrong answers, however often it is issued again. An expired, killed, replaced or used-up code is never accepted, and a live one is never refused. `Issue` never returns a dead code. |
| `spec/KeyRotation` | During the three deployments of a key rotation, a token that has not expired verifies on every instance. |

```sh
bash <formal-verify>/scripts/tlc-matrix.sh "$PWD/auth/spec/EmailCode.matrix"
python3 <formal-verify>/scripts/mutate.py "$PWD/auth/spec/EmailCode.mutations"
```
