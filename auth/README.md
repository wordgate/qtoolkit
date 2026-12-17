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
err = kit.SetCookies(c, tokens)           // a browser; 403 if another site sent the request. An app puts tokens in the body
kit.Revoke(ctx, sessionID); kit.RevokeUser(ctx, userID)

r.GET("/api/x", kit.Required(), handler)  // a valid access token
r.GET("/api/y", kit.Required(), kit.RequireLive(), handler) // and a session the store still knows
```

`Kit` embeds `*Verifier`, so it has `Required`, `Optional` and `Verify` too.

### Signing in

`Login` starts a session for a user the service has already authenticated. The kit has handlers for the two usual
ways, so that a service does not copy their security steps. The service supplies one function that finds an account,
and, for codes, one that mails:

```go
find := func(ctx context.Context, email string) (*auth.Account, error) {
	u, err := users.ByEmail(ctx, email) // as your database matches it; nil, nil when there is none
	if err != nil || u == nil {
		return nil, err
	}
	return &auth.Account{ID: u.ID, Email: u.Email, PasswordHash: u.PasswordHash}, nil // ID and Email are required
}
mail := func(ctx context.Context, to, code string) error { return mailer.Send(ctx, to, "Your code", code) }

limiter, codes := auth.NewLimiter(rdb), mustCodes(auth.NewCodes(rdb)) // codes needs auth.code_secret; mustCodes: your own error handling
r.POST("/auth/login", kit.PasswordLogin(limiter, find))      // {"email", "password"}
r.POST("/auth/code", auth.SendCode(codes, find, mail))       // {"email"}
r.POST("/auth/code/login", kit.CodeLogin(codes, find))       // {"email", "code"}
r.SetTrustedProxies(nil)                                     // see below
```

Nothing is mounted for you and there is no user store: sign-up, changing a password and a second factor stay with
the service. A browser asks for cookies with `?cookies=1`, an app gets `{accessToken, refreshToken, expiresIn}` in
the body. A body is JSON, at most 1 MiB, validated by `api.Bind`. Answers carry `Cache-Control: no-store`. An account
with an empty `ID` or `Email` is a 500, never a login. Several brands: give each its own `codes.WithPrefix("brand:")`
and `limiter.WithPrefix("brand:")` and the same address gets separate codes and separate limits per account. The limit
per IP stays shared by all brands. A prefix counts exactly as given (`"Brand:"` and `"brand:"` are two brands); the
typed account is folded first, so no prefix and account together can make the key of another pair.

`SendCode` answers at once and mails in the background, with a context that outlives the request and a 30 second limit.
`mail` must respect its context, or the limit does not work. An error or a panic in `mail` is logged with `slog`, so set up
your handler; where the address or the code appears literally in the text, in any ASCII case, it becomes `[redacted]`.

GORM's default logger prints failed and slow statements with their parameters, so a typed address can reach the SQL
log: set `ParameterizedQueries` in your GORM logger if you do not want that.

**Tell Gin who your proxies are.** The limits count by `c.ClientIP()`, and Gin by default believes every
`X-Forwarded-For`: whoever makes up a new address for each request gets around them. Call `r.SetTrustedProxies(nil)`
without a proxy in front, or with the addresses of your load balancer. Behind a unix socket `ClientIP()` may be empty and
then all users share one counter: check what it returns first.

**What the handlers do, in this order, if you write your own route.** Each step has a test that fails without it.

1. `auth.RefuseCrossSite(c)` first, before anything is counted or looked up. A form on another site could otherwise use
   up the visitor's limits through their own browser, and, with the right credentials, sign them in to the attacker's
   account. `SetCookies` makes the same check at the end, as a safety net.
2. Read a size-limited JSON body (Gin's `ShouldBindJSON` has no limit and does not insist on a JSON content type).
3. Look the user up, then count (`Limiter.Attempt`, `Codes`) on the **stored** address, not the typed one. The kit folds
   only ASCII case and spaces; a database collation folds more (`é` = `e`), and with the typed address someone who owns
   a look-alike domain would get a code by mail for the real user. A missing account takes the same path, counted by
   what was typed: `SendCode` issues a code and throws it away, and `CodeLogin` checks and then answers 422 even when
   the code is right (a sign-up code may exist for that address).
4. Check before answering: `CheckPassword` against an empty hash for a missing account, so that it takes as long as a wrong
   password; the same 401 or 422 either way.
5. `Limiter.Succeeded` clears only the account+IP counter, so a stolen password cannot reset the others.
6. `Login`, then **look the account up again**: if it is gone, or its ID, address or password hash differ, or the lookup
   fails, end the new session and answer 401 or 422 (500 for the failed lookup), with no token or cookie sent. A change of
   the password or the address between the first lookup and `Login` would otherwise leave a session of the old one, as
   long as the change ends the sessions after it stored the new value (see "Changing a password";
   `spec/PasswordChange.tla`). So `find` must read the primary database, not a replica. Then `SetCookies` or the body,
   with `Cache-Control: no-store`.
7. Mail in the background: sending inside the request takes longer than answering without an account.


`Codes` also works on its own (`Issue` returns the code, `Check` accepts it), for sign-up and other flows:

- To sign up with a code there is no stored address yet: issue and check for the typed one, store exactly that one, and
  refuse it if the lookup finds an account.
- A code is six digits and valid for 10 minutes. Issuing again within that time returns **the same code** (a delayed
  first mail stays usable) with a fresh 10 minutes, and does not reset the wrong attempts. A code that was used or killed
  is gone; the next `Issue` makes a new one.
- **Five wrong checks kill a code**, even the right one afterwards. A code that was just used is accepted once more
  within 10 seconds (double click, lost response).
- A wrong, expired, killed or never issued code is the same 422, so the answer says nothing about the cause. Redis holds
  a random nonce, not the code, so a redis dump gives no codes.
- **What a 429 tells.** An address with an account and one without answer the same: both count, with the same
  limits, in redis, and `SendCode` and `CodeLogin` give the same 200, 422, 429 or 503. The one
  difference is that spellings your database treats as one account share a counter, and spellings of a missing account
  do not.
- Limits: per account 5 issues an hour, 10 checks per 15 minutes and 30 checks a day; per IP 20 issues an hour.
- Limits are counted in order and a request that one of them refuses is not counted by the ones after it: for codes
  the IP first, then the account; for checks 15 minutes, then the day; for passwords account and IP, IP, account. So an
  address over its own limit cannot use up an account's limits.
- **Known cost:** anyone can still use up a stranger's limits. With codes: from several addresses, or from one that
  asks for all 5 codes of an account (and the 10 checks), which blocks e-mail login for that address for up to a day.
  With passwords: one address gets 40 guesses an hour, so three use up the 100 of the account, which blocks its
  password login for the rest of that hour. Other ways of signing in are not affected.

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
  `{"refreshToken": "..."}` returns `{accessToken, refreshToken, expiresIn}` in the body.
- **Browsers** get `HttpOnly`, `Secure`, `SameSite=Lax`, `Path=/` cookies from `SetCookies`. The names are
  `__Host-auth_access` and `__Host-auth_refresh`: the browser then refuses a cookie that a sibling subdomain sets, but
  it requires `Path=/` and no `Domain`. With `auth.cookie_domain` set (to share the login between subdomains) the names
  are `auth_access` and `auth_refresh` and the cookies carry that domain. `POST /auth/refresh` with the cookie returns
  new cookies and nothing else: the tokens are not in the body.
- With an `Authorization` header the cookie is ignored. A request that authenticates with a cookie passes
  `http.CrossOriginProtection`: a state-changing request from another site gets 403, unless its origin is in
  `auth.trusted_origins`. Bearer requests need no such check.
- `SetCookies` refuses a request from another site itself, with the same check (`auth.trusted_origins` exempt): it sets
  no cookie and returns an error that `api.Fail` answers with 403. A form on another site can then not sign the visitor
  in to the attacker's account, even in a login route that forgets the check. A GET (the callback of a social login) and
  a request without `Origin` and `Sec-Fetch-Site` (an app, curl) pass. Check the error: ignoring it sends a 200 with no
  cookie.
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

Sessions are never deleted by themselves: run `gormstore`'s `Purge(ctx, before)` from a daily job. It deletes the
sessions that expired before `before`. Each refresh adds a token row, which goes with its session: one that is always
online holds up to 4,320 of them (10 minutes of `access_ttl`, 30 days of `session_ttl`). The server's `binlog_format`
must not be `STATEMENT` (MariaDB's default, `MIXED`, is fine): Purge runs at READ COMMITTED, and MariaDB refuses
such writes with statement-based logging.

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
| `spec/PasswordChange` | Once a password change and a login that overlapped it are both over, no session of the old password is live. Tokens leave only if the account was the same before and after `Login`. |
| `spec/KeyRotation` | During the three deployments of a key rotation, a token that has not expired verifies on every instance. |

```sh
bash <formal-verify>/scripts/tlc-matrix.sh "$PWD/auth/spec/EmailCode.matrix"
python3 <formal-verify>/scripts/mutate.py "$PWD/auth/spec/EmailCode.mutations"
```
