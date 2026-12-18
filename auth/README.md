# auth

One auth kit for all services: passwords, e-mail codes, rotating sessions, access tokens, login limits and Gin
middleware. Social login, TOTP and Casbin are separate modules (`auth/social`, `auth/totp`, `auth/authz`), and the
MariaDB session store is `auth/gormstore`. `auth/oidc` makes the service an OpenID provider for other programs.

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

r.GET("/api/x", kit.Required(), handler)  // a valid access token of a live session
r.GET("/api/y", kit.Optional(), handler)  // the same, or a guest without a token
```

`kit.Required()` and `kit.Optional()` read the session on every request, one lookup by primary key: after `Revoke`,
`RevokeUser`, a logout or the end of the session its access token is a 401 at once, and if the store fails the answer
is 503. `kit.Verifier.Required()` checks the token alone and saves that read. The price: after a password reset or a
sign-out everywhere, whoever holds the old access token can go on reading **and writing** for up to `access_ttl`
(10 minutes). `kit.Verify` also checks the token alone.

### Signing in

`Login` starts a session for a user the service has already authenticated. The kit has handlers for the two usual
ways, and one for setting a new password with a code, so that a service does not copy their security steps. The service
supplies one function that finds an account, and, for codes, one that mails:

```go
find := func(ctx context.Context, id auth.Identity) (*auth.Account, error) {
	u, stored, err := users.ByIdentity(ctx, id) // as your database matches it; nil, nil when nobody holds it
	if err != nil || u == nil {
		return nil, err
	}
	return &auth.Account{ID: u.ID, Identity: stored, PasswordHash: u.PasswordHash}, nil // the identity as stored
}
mailCode := func(ctx context.Context, to auth.Account, code string) error {
	return mail.Send(ctx, &mail.Message{To: to.Identity.Value, Subject: "Your code", Body: code})
}
store := func(ctx context.Context, was auth.Account, hash string) (bool, error) { // only if the account is still the same
	res := db.WithContext(ctx).Exec(`UPDATE users SET password_hash = ? WHERE id = ? AND password_hash = ?
		AND EXISTS (SELECT 1 FROM identities WHERE account_id = users.id AND type = ? AND value = ?)`,
		hash, was.ID, was.PasswordHash, was.Identity.Type, was.Identity.Value)
	return res.RowsAffected == 1, res.Error
}

limiter, codes := auth.NewLimiter(rdb), mustCodes(auth.NewCodes(rdb)) // codes needs auth.code_secret; mustCodes: your own error handling
r.POST("/auth/login", kit.PasswordLogin(limiter, find, store))         // {"email", "password"}
r.POST("/auth/code", auth.SendCode(codes, find, mailCode))             // {"email"}
r.POST("/auth/code/login", kit.CodeLogin(codes, find))                 // {"email", "code"}

resets := codes.WithPrefix("password:")                                // a login code sets no password
r.POST("/auth/password/code", auth.SendCode(resets, find, mailCode))   // {"email"}
r.POST("/auth/password", kit.SetPassword(resets, find, store))         // {"email", "code", "password"}
r.SetTrustedProxies(nil)                                               // see below
```

`store` is also what `PasswordLogin` replaces a hash of an older service with: see "Users of an older service".

**Identities.** A person signs in by an `Identity{Type, Value}`: an e-mail address (`auth.Email`) or the subject a
provider gives (`"google"`, `"microsoft"`, `"github"`, any other). An account holds any number of them, and each one
belongs to one account only: keep them in a table of their own with a unique key on `(type, value)`. A school's
address is then one identity among others, and the account stays with the person when the school takes the address
back. The handlers sign in by e-mail: they ask `find` for `Identity{auth.Email, <what was typed>}` and mail codes to
the address that `find` returns, as it is stored. The limits count on the account's ID, so that another address of the
same account gives no more guesses. See "Adding and removing an identity" and "Signing in with a provider".

Nothing is mounted for you and there is no user store: sign-up, changing a password and a second factor stay with
the service. A browser asks for cookies with `?cookies=1`, an app gets `{accessToken, refreshToken, expiresIn}` in
the body. A body is JSON, at most 1 MiB, validated by `api.Bind`. Answers carry `Cache-Control: no-store`. An account with an empty `ID`, or with another identity than an address, is a 500, never a login. Several brands: give
each its own `codes.WithPrefix("brand:")` and `limiter.WithPrefix("brand:")` and the same account gets separate codes and
separate limits per brand. The limits
per IP stay shared by all brands. A prefix counts exactly as given (`"Brand:"` and `"brand:"` are two brands); the
typed account is folded first, so no prefix and account together can make the key of another pair. A purpose, such as
setting a password, is a prefix too.

**A code is for the account and the address as they were when the code was sent.** When the account no longer holds the
address (it was removed, or another account holds it now) or the password hash changes, every code sent before is dead,
for signing in and for a new password. A code sent to one address of an account opens nothing by another. `SetPassword` ends all sessions of the
user and starts none. It answers a password that is too short or too long before it looks at the code, so the code is
not spent on it. `store` must compare and write in one statement: two requests with the same code, or a change of the
address in between, then store one password or none. After a 500 or 503 the password may be stored and
old sessions may be alive: the user has to set it once more, with a new code.

`SendCode` answers at once and mails with `SendInBackground`: a context that outlives the request and a 30 second
limit, which the function that mails must respect. An error or a panic is logged with `slog`, so set up your handler;
where the address or the code appears literally in the text, in any ASCII case, it becomes `[redacted]`. Use
it for the mails that the service sends itself, such as an invitation, with whatever must not reach the log:

```go
auth.SendInBackground(ctx, func(ctx context.Context) error { return mail.Send(ctx, invitation) }, address, link)
```

`limiter.Allow(ctx, key, limit, window)` limits anything else: a 429 after `limit` uses of the key in the window, a 503
when redis is down. Build the key from what the service knows, such as `"invite:" + userID`. It counts exactly as given,
and the window starts with the first use and ends as a whole: around its end up to twice the limit can pass.

A handle of `qtoolkit/db` keeps values out of the SQL log. GORM's own default logger prints failed and slow statements
with their parameters, so a typed address can reach the log: set `ParameterizedQueries` if you bring your own handle.

**Tell Gin who your proxies are.** The limits count by `c.ClientIP()`, and Gin by default believes every
`X-Forwarded-For`: whoever makes up a new address for each request gets around them. Call `r.SetTrustedProxies(nil)`
without a proxy in front, or with the addresses of your load balancer. Behind a unix socket `ClientIP()` may be empty and
then all users share one counter: check what it returns first.

**What the handlers do, in this order, if you write your own route.** Each step has a test that fails without it.

1. `auth.RefuseCrossSite(c)` first, before anything is counted or looked up. A form on another site could otherwise use
   up the visitor's limits through their own browser, and, with the right credentials, sign them in to the attacker's
   account. `SetCookies` makes the same check at the end, as a safety net.
2. Read a size-limited JSON body (Gin's `ShouldBindJSON` has no limit and does not insist on a JSON content type).
3. Look the user up, then count (`Limiter.Attempt`, `Codes`) on the **account**, whichever of its addresses was typed,
   and mail to the address as **stored**, not as typed. A database collation folds more than case (`é` = `e`), and with
   the typed address someone who owns a look-alike domain would get a code by mail for the real user. A code is good
   only with the address it went to. A missing account takes the same path, counted by what was typed: `SendCode` issues a code and throws it away, and
   `CodeLogin` checks and then answers 422 even when the code is right (a sign-up code may exist for that address).
4. Check before answering: `CheckPassword` against an empty hash for a missing account, so that it takes as long as a wrong
   password; the same 401 or 422 either way. Every refusal of `CheckPassword` takes at least 250 ms.
5. `Limiter.Succeeded` clears only the account+IP counter, so a stolen password cannot reset the others.
6. `Login`, then **look the account up again**: if it is gone, or anything about it differs, or the lookup
   fails, end the new session and answer 401 or 422 (500 for the failed lookup), with no token or cookie sent. One
   difference is allowed after a password: another hash that the typed password matches too, because another login of
   the user may have replaced an old one. A change of
   the password, or an address removed, between the first lookup and `Login` would otherwise leave a session of the old one, as
   long as the change ends the sessions after it stored the new value (see "Changing a password";
   `spec/PasswordChange.tla`). So `find` must read the primary database, not a replica. Then `SetCookies` or the body,
   with `Cache-Control: no-store`.
7. Mail in the background (`SendInBackground`): sending inside the request takes longer than answering without an account.
8. For a new password: check its length before the code, store it only for the unchanged account, then `RevokeUser`, also
   when storing returned an error (it may be stored all the same) and when the client has hung up
   (`spec/PasswordReset.tla`).

`Codes` also works on its own (`Issue` returns the code, `Check` accepts it, both with the client's IP), for sign-up and
other flows. These codes belong to the name they were issued for, not to an account, and the handlers do not accept them:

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
  limits, in redis, and `SendCode`, `CodeLogin` and `SetPassword` give the same 200, 422, 429 or 503. The one
  difference is that the addresses of one account, and the spellings your database treats as one, share a counter,
  while those of a missing account do not: whoever knows two addresses can find out that they are of one account by
  using up the limits of one. Counting per address instead would give a password guesser as many tries as the account
  has addresses.
- Limits: 5 issues per account and 20 per IP an hour; 10 checks per account and IP a day, 60 per IP an hour, 30 per
  account a day.
- Limits are counted in order and a request that one of them refuses is not counted by the ones after it: for codes
  the IP first, then the account; for checks and passwords account and IP, IP, account. So an address over its own limit
  cannot use up an account's limits.
- **Known cost:** anyone can still use up a stranger's limits. With codes: one address can ask for all 5 codes of an
  account, again every hour, and then the user gets no new one in that hour. Checks need several addresses: one alone
  never uses up the 30 of an account (`spec/CodeLimits.tla`), three can, which blocks its codes for up to a day. With
  passwords: one address gets 40 guesses an hour, so three use up the 100 of the account, which blocks its password
  login for the rest of that hour. Other ways of signing in are not affected.
- Users behind one address (an office, a mobile network) share its limits: 20 codes and 60 checks an hour for all of them.

**Changing a password**, for a user who is signed in and has proved the old one. Store the new password first, then end
the sessions. In the other order a login with the old password can still start a session in between, and it would
survive:

```go
func changePassword(ctx context.Context, userID, newPassword string) error {
	hash, err := auth.HashPassword(newPassword) // 8 to 256 characters, else a 422
	if err != nil {
		return err
	}
	if err := users.SetPasswordHash(ctx, userID, hash); err != nil { // first
		return err
	}
	return kit.RevokeUser(ctx, userID) // then: every session ends, also if the client has hung up
}
```

An error from `RevokeUser` means that the old sessions are still alive, so never ignore it: report it or try again.
Call `kit.Login` afterwards if the user should stay signed in on this device.

**Users of an older service** sign in with the password they have. `CheckPassword`, and so `PasswordLogin`, also reads

- bcrypt: `$2a$`, `$2b$`, `$2y$`, any cost;
- PBKDF2 with SHA-256 as go-crypt and passlib write it: `$pbkdf2-sha256$<rounds>$<salt>$<key>`.

`find` returns such a hash as it is stored. After a login that succeeded, `PasswordLogin` stores an argon2id hash of the
same password in its place, with `store`. There is nothing to switch on and nothing to migrate beforehand.

- The column must hold 97 characters; `varchar(255)` is a good size. Check that first: a database that cuts off what does
  not fit would lock the user out.
- Only `PasswordLogin` replaces hashes. A route of your own that calls `CheckPassword` lets these users in, but they keep the
  old hash.
- If storing fails, the login succeeds all the same, the error is logged, and the next login tries again.
- A password set meanwhile is never overwritten, because `store` compares the old hash in its `UPDATE`
  (`spec/PasswordChange.tla`).
- A password shorter than 8 characters goes on working and gets its new hash too. The length is a rule for choosing one.
- bcrypt reads 72 bytes and ignores the rest. With 72 bytes or more nobody can tell whether the whole password was typed
  right, so such a hash stays as it is, and goes on working. The same goes for a login with a NUL character in the
  password: both old formats take "abc12" and some longer spellings with a NUL for one password.
- **The codes sent before it are dead.** A code is for one password hash, so the one login that replaces the hash ends every
  code the account has been sent, for signing in, for a new password and for a new identity (below), also one that is being
  used at that moment: a 422, and the user asks for another. This happens once per account.
- Whoever does not sign in with the password keeps the old hash. Count what is left with
  `password_hash <> '' AND password_hash NOT LIKE '$argon2id$%'`.
- A hash of any other kind is a 401 for the user and an error in the log. A new password by code replaces that one too.

**What the time tells.** bcrypt and PBKDF2 take longer than argon2id: 53 and 50 ms against 20 ms on our test server
(cost 10; 310,000 rounds). A quick refusal would mean "no account" and a slow one "an account with an old hash". So every
refusal waits until 250 ms have passed, without using the processor, and then all of them take 250 to 251 ms. A login that
succeeds does not wait. The difference shows again where one check takes longer than that: on a busy server (with 16
checks at once on 4 cores, half of those of a PBKDF2 hash took 299 ms or more, and half of those without an account 253) or
with a bcrypt cost of 13 or more. The limits (100 attempts from an IP in 15 minutes) keep that slow to use, and an account
with an argon2id hash and no account at all take the same work in any case.

**Adding and removing an identity.** There is no handler for it, because services differ in what else changes with it.
These rules hold for all of them. `u` is the user of the session, read from the primary database in both steps:

```go
idCodes := codes.WithPrefix("identity:") // a login or password code adds no address, nor the other way round
key := func(u User, address string) string { // what a code is good for
	return strings.Join([]string{u.ID, u.PasswordHash, address}, " ")
}

// POST {"email"}, behind kit.Required(), within 10 minutes of signing in
err := limiter.Allow(ctx, "identity:"+u.ID, 5, time.Hour)
code, err := idCodes.Issue(ctx, key(u, in.Email), c.ClientIP())
auth.SendInBackground(ctx, mailTo(in.Email, code), in.Email, code) // to the new address

// POST {"email", "code"}, behind kit.Required(), within 10 minutes of signing in
err := idCodes.Check(ctx, key(u, in.Email), c.ClientIP(), in.Code)
res := db.WithContext(ctx).Exec(`INSERT INTO identities (account_id, type, value)
	SELECT id, 'email', ? FROM users WHERE id = ? AND password_hash = ?`, in.Email, u.ID, u.PasswordHash)
```

1. **Ask the user to sign in again first**, in any way they have, and refuse unless `auth.From(ctx).AuthTime` is within
   the last 10 minutes. Whoever has only the session, from a stolen token or an open laptop, could otherwise add an
   address of their own and then set a password with a code. An account that signs in only with a provider has no
   password to ask for; signing in again works for every account.
2. **The code belongs to the user, the password hash and the new address.** It proves that the user reads that mailbox,
   so it is good for that address only, and the one to store is the one it was checked with. After a new password the
   key is another one and the code was never issued. Clean the address up (spaces, case) in the same way in both steps.
3. **Mail it to the new address**, with `SendInBackground`. Do not say in the first step that another account holds the
   address; the unique key on `(type, value)` says so in the second, to somebody who reads that mailbox.
4. **Limit the mails with `Allow`.** `Issue` counts per key, and here that is per new address: without `Allow` only the
   20 per IP an hour stop a user from mailing codes to strangers.
5. **Compare and write in one statement.** Between `Check` and the `INSERT` the password can change, and a code is
   accepted twice within 10 seconds. No row inserted means a 422, as for a wrong code.

To remove one, after the same new sign-in:

```go
err := db.Transaction(func(tx *gorm.DB) error {
	var held []Identity // all of the account's, locked: two removals at once wait for each other
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("account_id = ?", u.ID).Find(&held).Error; err != nil {
		return err
	}
	if len(held) < 2 {
		return errLastIdentity // a 409: nobody could sign in any more
	}
	return tx.Where("account_id = ? AND type = ? AND value = ?", u.ID, id.Type, id.Value).Delete(&Identity{}).Error
})
revoked := kit.RevokeUser(context.WithoutCancel(ctx), u.ID) // also after an error: it may be removed all the same
```

6. **The last identity stays**, and the check and the removal are one transaction that locks the account's identities.
7. **End the sessions after the identity is removed**, also when the removal returned an error, and do not ignore an error
   of `RevokeUser`. In the other order a login with a code from that mailbox could start a session in between and keep
   it (`AddressMoves` in `spec/PasswordReset.tla`). In this order every code that went to the address is dead, because
   `find` no longer returns the account for it, until the address comes back to the account within the 10 minutes of
   the code.
8. Whoever could read that mailbox, a school for its own domain, could also have set a password with a code. When the
   removal is meant to shut them out, ask for a new password in the same step.

**Signing in with a provider.** `auth/social` gives the provider's name and subject; the subject is the identity, never
the address the provider reports:

```go
social.Mount(r, func(c *gin.Context, id social.Identity, returnTo string) {
	ident := auth.Identity{Type: id.Provider, Value: id.Subject}
	// signed in, within 10 minutes: add ident to that account (the unique key refuses it if another holds it)
	// otherwise: the account that holds ident signs in with kit.Login and kit.SetCookies
	// nobody holds it: sign up, with id.Email as a second identity only if EmailVerified and nobody holds that address
})
```

Never sign in to an account because the provider reports one of its addresses: the provider checked the address once,
which does not say the person still owns it (`auth/social/README.md`). The user who wants to use a provider with an
existing account signs in first and adds it.

## Verifying service

```go
v, err := auth.NewVerifier()              // auth.jwks_url, auth.issuer and auth.audience
r.GET("/api/x", v.Required(), func(c *gin.Context) {
    p, _ := auth.From(c.Request.Context()) // Principal{UserID, SessionID, MFA, AuthTime}
})
```

- A verifying service has no sessions: it accepts the access token of a revoked session until the token expires, at most
  `access_ttl`.
- `Required`: 401 without a valid token. `Optional`: no token is a guest, a bad or expired token is still 401, also in a
  cookie: a verifying service cannot renew it, the client calls `POST /auth/refresh` at the issuer and tries again.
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
- Both cookies live as long as the session (`session_ttl`); the access token in its cookie expires after `access_ttl`.
  `kit.Required()` and `kit.Optional()` renew it themselves: when the access cookie is missing or its token is refused
  and the refresh cookie is there, they refresh, set both cookies again with `Cache-Control: no-store`, and go on with
  the new token. A page that is opened by a link, with no script to call `/auth/refresh`, works too. If the session has
  ended they clear both cookies: `Optional` then sees a guest, `Required` answers 401. A failing store is a 503 and keeps
  the cookies. A bearer token is never renewed.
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

## Refresh tokens

A refresh token works once. A retry within 10 seconds after its first use (the response was lost, two tabs) gets a new
token; used later, it revokes the whole session. The requests of one page that renew their cookies at the same time
are such retries.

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
leaked key until it is restarted. Services with `auth.keys` pick the change up with their next deployment. `kit.Required()` alone
does not help against a leaked key: who holds it can name any live session.

## Tests

`authtest.Configure(t)` sets every `auth.*` key that an issuing service needs, with keys made for the run. With
`mailtest.Configure(t)` of [`mail`](../mail) the codes arrive in the test, and with `crudtest.DSN(t)` of
[`crud`](../crud) requests can race on a real database. [`example/main_test.go`](../example/main_test.go) uses all three.

## Models

TLA+ models of the parts where requests race. TLC tries every order of the modelled steps at
the small sizes in the `.matrix` file; the `.mutations` file lists bugs that the properties
must catch. A model is a description by hand, not the code: its header says what it assumes and
leaves out. Change the model with the code, then run both commands.

| Model | What it checks |
|---|---|
| `spec/RefreshSession` | No refresh succeeds after a revoke. A used token that arrives later than the window ends the session; one that arrives in time gets a working token, even if it waits for the lock. A token is used for the first time once. |
| `spec/PasswordReset` | A code sets a password only while the account is the one it was mailed for: not after its address or password changed, so once. Afterwards no session of the old account is live, also one whose login was still running, unless ending the sessions failed, and then the answer is an error. A login that replaces an old hash never overwrites the new password. |
| `spec/CodeLimits` | Whatever one address does, the daily limit of an account never refuses a check of its user from another address. |
| `spec/EmailCode` | A code gets at most 5 wrong answers, however often it is issued again. An expired, killed, replaced or used-up code is never accepted, and a live one is never refused. `Issue` never returns a dead code. |
| `spec/PasswordChange` | Once a password change and the logins that overlapped it are over, no session of the old password is live. Tokens leave only if the password still opens the account after `Login`. A login that replaces an old hash never overwrites a new password, and neither it nor a failure to store it makes a right password fail, for itself or for another login at the same time. |
| `spec/KeyRotation` | During the three deployments of a key rotation, a token that has not expired verifies on every instance. |

```sh
bash <formal-verify>/scripts/tlc-matrix.sh "$PWD/auth/spec/EmailCode.matrix"
python3 <formal-verify>/scripts/mutate.py "$PWD/auth/spec/EmailCode.mutations"
```
