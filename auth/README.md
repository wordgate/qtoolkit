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
  body or an `Authorization` header marks an app, which another site cannot imitate.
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
