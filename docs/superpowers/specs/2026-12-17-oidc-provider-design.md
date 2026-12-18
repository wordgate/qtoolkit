# OIDC provider kit design (board #6)

Status: approved by the owner on 2026-12-17 and implemented in `auth/oidc`. The module's README is the guide; this
document keeps the reasons.

Claims are marked **[ran]** (a program or the official test suite showed it), **[read]** (in the source of
`zitadel/oidc` v3.55.1 or of this repository) or **[open]** (not checked yet).

## Intent

A service that signs people in with the `auth` kit can also be the identity provider for other programs: "sign in
with our account" for a shared laptop's login screen, a command-line tool, or a web application.

Two consumers define the scope. They exist and have a written contract with an older provider; this document calls
them by their shape:

| Client | Kind | Needs |
|---|---|---|
| `laptop` | public, runs on shared computers | authorization code + PKCE; a new sign-in every time; business facts from UserInfo |
| `cli` | public, runs on a person's computer | authorization code + PKCE, refresh tokens, device code; its access token is accepted by the service's own API |

**Goals**

- A service integrates with two functions about its own users, one page and one configuration block.
- Password change, kick-out and "sign out everywhere" also end what other programs got, without a second call.
- The official OpenID Foundation tests (Basic OP and Config OP) pass before the first release, and can be repeated
  with one command.

**Non-goals**

- No identity centre: no user table, no client self-registration, no admin pages.
- No business concept in the kit. Organisations, roles and facts are scopes and claims the service defines.
- No own cryptography: signing, verification and protocol parsing are the library's.

**What would make it a failure**: a service has to understand OAuth to integrate, or a person who was kicked out
keeps a working refresh token.

## Approaches

| | A. Wrap `op.Provider` of zitadel/oidc (chosen) | B. Wrap its newer `Server` API | C. Run a separate identity server |
|---|---|---|---|
| We write | storage, a strict front, the approval step | the same, and every endpoint's logic | user synchronisation, a second deployment |
| Risk | some checks are in places we must know about (listed below) | marked experimental until v4 **[read]** | two account systems to keep equal |

A is what the owner chose on board #3. The library is maintained (v3.55.1 of 2026-12-08, Apache-2.0); v4 exists as a
pre-release only, so v3 it is. A throwaway provider on v3.55.1, with the shape described here but in memory, ran
against the official suite: **35 Basic modules and 1 Config module, 0 failures [ran]**. Details under
[Conformance](#conformance).

## What a service writes

Configuration, read with viper like every module:

```yaml
auth:
  issuer: "https://accounts.example.com"    # already there for the auth kit
  oidc:
    login_url:  "https://accounts.example.com/signin"   # opened as ?request=<id>
    device_url: "https://accounts.example.com/device"   # opened as ?user_code=<code>
    signing_key: "2026-12"
    keys:
      - kid: "2026-12"
        private_key: "YOUR_RS256_PRIVATE_KEY_PEM"
    clients:
      - id: "laptop"
        name: "Shared laptop"
        redirect_uris: ["http://127.0.0.1:48123/callback"]
        scopes: ["openid", "email", "org:*", "facts"]
        reauthenticate: true
      - id: "cli"
        name: "Command line"
        redirect_uris: ["http://127.0.0.1/callback"]
        scopes: ["openid", "email", "offline_access"]
        device: true
        audience: "api"
```

Code, complete except for the service's own `users` and its HTML:

```go
sessions := gormstore.New(db)                  // already there
kit, err := auth.New(sessions)                 // already there

op, err := oidc.New(db, sessions, oidc.Users{
    // Runs before every token is issued, also on refresh.
    Tokens: func(ctx context.Context, g oidc.Grant) (oidc.TokenClaims, error) {
        u, err := users.Find(ctx, g.UserID)
        if err != nil {
            return oidc.TokenClaims{}, err     // 503: the client tries again
        }
        if u == nil || u.Disabled {
            return oidc.TokenClaims{}, oidc.ErrDenied
        }
        return oidc.TokenClaims{ID: map[string]any{"name": u.Name}}, nil
    },
    // Runs when a client calls /userinfo.
    UserInfo: func(ctx context.Context, g oidc.Grant) (map[string]any, error) {
        return users.Facts(ctx, g.UserID, g.Scopes)
    },
})
err = op.Migrate()
op.Mount(router)                               // the protocol endpoints

// The sign-in page. It already exists; this is what it does when ?request= is present.
router.GET("/signin", kit.Optional(), func(c *gin.Context) {
    req, err := op.Request(c, c.Query("request"))
    switch {
    case err != nil:
        api.Fail(c, err)
    case req.Silent:                           // the client asked for no page at all
        approve(c)
    case req.SignIn:                           // nobody is signed in, or not recently enough
        render(c, "password", req)             // signs in with the auth kit, then posts /signin/approve
    default:
        render(c, "continue", req)             // "Continue to <client name>?"
    }
})
router.POST("/signin/approve", kit.Required(), approve)

func approve(c *gin.Context) {
    to, err := op.Approve(c, c.Query("request"), nil, "pwd")
    if err != nil {
        api.Fail(c, err)
        return
    }
    c.Redirect(http.StatusSeeOther, to)
}

// The service's own API, called by the command-line tool.
router.GET("/api/cli/me", op.Required("api"), func(c *gin.Context) {
    g, _ := oidc.From(c.Request.Context())
    api.OK(c, g.UserID)
})
```

The device page has the same form with `op.Device`, `op.ApproveDevice` and `op.DenyDevice`.

### Public surface

```go
package oidc // github.com/wordgate/qtoolkit/auth/oidc

type Grant struct {
    ID, UserID, ClientID string
    Scopes               []string
    AMR                  []string
    AuthTime             time.Time
}
type TokenClaims struct{ ID, Access map[string]any }
type Users struct {
    Tokens   func(context.Context, Grant) (TokenClaims, error)
    UserInfo func(context.Context, Grant) (map[string]any, error)
}
var ErrDenied error

func New(db *gorm.DB, sessions auth.SessionStore, users Users) (*Provider, error)
func (p *Provider) Migrate() error
func (p *Provider) Purge(ctx context.Context, before time.Time) error
func (p *Provider) Mount(r gin.IRouter)
func (p *Provider) Required(audience string) gin.HandlerFunc
func From(ctx context.Context) (Grant, bool)

type Request struct {
    ClientID, ClientName, LoginHint string
    Scopes                          []string
    Silent, SignIn                  bool
}
func (p *Provider) Request(c *gin.Context, id string) (Request, error)
func (p *Provider) Approve(c *gin.Context, id string, scopes []string, amr ...string) (redirect string, err error)
func (p *Provider) Deny(c *gin.Context, id string) (redirect string, err error)

type Device struct {
    ClientID, ClientName string
    Scopes               []string
}
func (p *Provider) Device(c *gin.Context, userCode string) (Device, error)
func (p *Provider) ApproveDevice(c *gin.Context, userCode string, amr ...string) error
func (p *Provider) DenyDevice(c *gin.Context, userCode string) error
```

### Who does what

| Kit | Service |
|---|---|
| Endpoints, parameter checks, error format, discovery document, key set | Sign-in page, "continue" page, device page: HTML, wording, languages |
| PKCE, redirect URI, state and nonce, single use, rotation, expiry | Finding the user; password or other sign-in through the `auth` kit |
| Whether the sign-in is recent enough for this request | Which method was used (`amr`), given to `Approve` |
| Which registered scopes a request gets | What its own scopes mean, and refusing (`ErrDenied`) who may not have them |
| Ending grants when the user's sessions end | Calling `Kit.RevokeUser` after a password change, as today |
| Storage and `Purge` | Running `Purge` from a job; rate limits (proxy or middleware) |

Two duties of the service that the kit cannot check, stated in the README:

- The device page shows the client's name and waits for a click, also when the code came in the URL. Otherwise a
  link is enough to sign in an attacker's device.
- The device page limits attempts per person, for example with `auth.Limiter`. A user code has 8 letters of a
  20-letter alphabet and lives 10 minutes.

## Endpoints, scopes and claims of the contract

### Endpoints

| Contract | In the kit | Note |
|---|---|---|
| `/.well-known/openid-configuration` | yes, own document | the library's lists grants and an introspection endpoint we do not offer **[ran]** |
| `/authorize`, `/authorize/callback` | yes | |
| `/oauth/token` | yes: code, refresh, device code | any other `grant_type` is refused before the library sees it |
| `/userinfo` | yes | content from `Users.UserInfo` |
| `/keys` | yes | |
| `/revoke` | yes | either token ends the whole grant |
| `/device_authorization` | yes | |
| `/end_session` | **no** | neither consumer calls it **[read]**; `/revoke` does the job |
| `/oauth/introspect` | **no** | only for opaque tokens or other resource servers; neither consumer calls it |
| client credentials, directory scopes | **no** | belonged to other consumers |

Paths are fixed at the library's defaults, which are the contract's. The kit answers at the root of the issuer.

### Scopes

| Scope | Owner |
|---|---|
| `openid`, `offline_access` | kit. `offline_access` gives a refresh token if the client is registered for it |
| `email`, `profile`, any other name | service: the kit passes the granted scopes to `Users`, which returns the claims |
| `org:<id>` | service: registered as `org:*`; a trailing `*` matches any non-empty rest |

A scope the client is not registered for is dropped, and the token response's `scope` shows what was granted.

### Claims

| Token | Kit | Service |
|---|---|---|
| ID token | `iss sub aud exp iat azp client_id at_hash c_hash nonce auth_time amr` | `TokenClaims.ID`: such as `email`, `email_verified`, `name`, `org`, `login_name`, `acr` |
| Access token | `iss sub aud exp iat nbf jti client_id auth_time amr scope` | `TokenClaims.Access`: such as `org` |
| UserInfo | `sub` | everything else |

A claim of the kit's column in the service's map is an error, not an override. The ID token's `aud` is the client
only; the access token's `aud` also has the client's `audience`, so an ID token is never accepted as an access token.
The library takes both from one method, `GetAudience` **[read]**; the request object answers differently once the
access token's claims were collected. A test pins the resulting claims.

## Where the contract and a newer account model disagree

The service for which this is built is moving to a simpler account model (one account per person, spaces instead of an
organisation tree, password sign-in). None of these points blocks the kit: each is answered in `Users` or in
configuration. Those marked **decide** need an answer before the service integrates.

| # | Contract | New model | Consequence |
|---|---|---|---|
| 1 | `login_name` has exactly one `@` and is the membership's address; the laptop makes its local user from it and refuses anything else | a login is an e-mail address **or** a plain name without `@`; a membership has no address | **decide**. Recommended: the service returns `<login>@<a fixed domain of the space>` for plain names, and never gives a name to another person |
| 2 | `email` and `email_verified` describe the person's own mailbox | only a recovery address, which may be a parent's | leave both claims out unless the login itself is a verified address. The laptop does not need them **[read]** |
| 3 | `amr` is `email`, `fed`, `pin` or `picture`; `acr` is `sf` or `kiosk` | password | `amr` is `pwd`. No `acr`: `laptop` ignores it, `cli` asks for a level only when its server configures one, which it does not **[read]** |
| 4 | `org_role` is owner, admin or member | owner, teacher or student | **decide**: the service maps its roles, or the laptop learns the new names |
| 5 | `org_nodes`: position in an organisation tree | no tree | leave the fact out; facts that fail to load never stop a sign-in on the laptop **[read]** |
| 6 | `classes` from the directory | classes belong to a plug-in | omit until a plug-in provides them |
| 7 | `age_band` | no birth date; everyone is treated as a child | always the youngest band |
| 8 | a grant per organisation decides whether an application may be used | no such grant | `Tokens` returns `ErrDenied` for non-members; no separate switch |
| 9 | re-authentication by e-mailed code or an external provider, with rules for each | password | the kit's rule is enough: the sign-in must be newer than the request |
| 10 | kiosk sessions and what they may not do | gone | nothing to carry over |

Differences between the contract and the kit, which are decisions of this design:

| # | Contract | Kit | Reason |
|---|---|---|---|
| 11 | a refresh token works once; a retry after a lost answer ends the grant | a retry within 10 seconds gets new tokens, later it ends the grant | the rule of `auth`, already approved and modelled; a dropped connection does not sign the tool out |
| 12 | each refresh token lives 30 days, so a grant can live for ever | a grant ends 30 days after the sign-in | the rule of `auth` sessions |
| 13 | a refresh may ask for fewer scopes | accepted, but the answer has the grant's scopes | neither consumer asks; OAuth lets the server decide as long as the response states the scope |
| 14 | `/end_session`, introspection, client credentials | absent | no consumer |
| 15 | built-in rate limits with fixed numbers | service or proxy | the kit has no store for counters |
| 16 | fixed loopback port for `laptop` | any port on 127.0.0.1 | RFC 8252 section 7.3, and what the library does; PKCE protects the code |

## Grants are sessions

The central decision. When a person approves a request or a device, the kit creates a **new row in `auth_sessions`**
through `auth.SessionStore`, and the grant takes that session's ID.

```
browser session S1 ──approve──▶ session S2 = grant of "cli" ──▶ refresh tokens, access tokens
        │                              │
   logout ends S1 only        Kit.RevokeUser ends S1 and S2
```

- **Kick-out and password change**: `Kit.RevokeUser` ends every session of the user, so every grant too. No new call,
  nothing to forget.
- **Logout in the browser** ends S1. The command-line tool stays signed in, as people expect.
- **Revoking one program**: `Kit.Revoke(grant.ID)`.
- **Delay**: refresh, code exchange, UserInfo and `op.Required` read the session each time, so they stop at once.
  Another service that only checks the signature accepts an access token until it expires, at most 10 minutes.
- **Lifetime**: 30 days (`auth.session_ttl`) with `offline_access`; otherwise 21 minutes, the longest time a request
  (10), its code (1) and its access token (10) can take.

OIDC refresh tokens have their own table. In `auth_refresh_tokens`, a token of the command-line tool could be sent to
`/auth/refresh` and become a full first-party session.

OIDC tokens cannot pass `kit.Required()`: that accepts ES256 from `auth.keys` only, while these are signed with RS256
from `auth.oidc.keys`. RS256 is what OpenID Connect requires every provider to support and what the contract says.

## Storage

Same practice as `auth/gormstore`: `Migrate`, `Purge` at READ COMMITTED, `varbinary` identifiers, `datetime(6)`, only
SHA-256 of secrets.

| Table | Columns |
|---|---|
| `oidc_requests` | `id`, `client_id`, `params` (JSON), `browser_hash`, `created_at`, `expires_at`, `grant_id`, `denied_at`, `code_hash` (unique), `code_expires_at`, `code_used_at` |
| `oidc_grants` | `id` (= session ID), `user_id`, `client_id`, `scopes`, `amr`, `auth_time`, `expires_at` |
| `oidc_refresh_tokens` | `token_hash`, `grant_id`, `used_at` |
| `oidc_device_codes` | `device_code_hash`, `user_code` (unique), `client_id`, `scopes`, `created_at`, `expires_at`, `state` (`pending`, `approved`, `denied`, `used`), `grant_id`, `last_polled_at` |

- **No table for access tokens.** The `jti` is `<grant ID>.<random>`, which is enough to find the grant **[ran]**.
- **No storage interface.** There is one implementation and no second in sight. Tests run on the real database.
- The user code is stored as it is: knowing it gives nobody a token, that takes the device code.
- `Purge(before)` deletes requests and device codes that expired before, and grants that expired before with their
  refresh tokens. The sessions are purged by `gormstore`.
- The library wants a `CryptoKey` for opaque tokens. We issue JWTs, and a code from one instance was redeemed at
  another with a different key **[ran]**, so it is random per process and not configured.

## State and concurrency

In this section "atomic" means one transaction whose first statement locks the row (`SELECT ... FOR UPDATE`) or one
conditional `UPDATE` whose row count is checked. The library calls storage several times per request **[read]**, so
each rule below names the call where it is enforced.

### Approve

1. Read the request; check the browser (below) and that the sign-in is recent enough.
2. Ask `Users.Tokens`. `ErrDenied` ends here.
3. Create session S2, copying user, MFA and time of sign-in from S1.
4. Read S1 again. If it ended, revoke S2 and answer 401.
5. Insert the grant and set `grant_id` where it is still empty and the request is neither denied nor expired. No row
   changed: revoke S2.

Step 4 closes the race with `RevokeUser`: if that ran before step 3, S1 is dead in step 4; if later, it ends S2
itself. This is the order of the `PasswordChange` model. A crash after step 3 leaves a session nobody holds a token
for; it expires.

### Authorization code

| State | Event | Result |
|---|---|---|
| approved | `/authorize/callback` | code stored as hash, 60 seconds |
| code live | token request | `Users.Tokens` is asked; then `code_used_at` is set, atomically, both in `AuthRequestByCode`; then the library checks client, redirect URI and PKCE |
| code used | token request | `invalid_grant`, and the grant's session is revoked |
| code expired | token request | `invalid_grant` |

The library reads the request, checks it, creates tokens and only then deletes it, with no transaction around
**[read]**. So the code is consumed in the first call. The service is asked before that: if it cannot answer, the
code is still good and the client tries again. The client is authenticated by the front before the library runs, or
anybody could burn a code. A wrong PKCE verifier therefore burns the code; that is
intended.

### Refresh token

| State | Event | Result |
|---|---|---|
| unused, session live | refresh | marked used, new token added, atomically |
| used ≤ 10 s ago | refresh | another new token |
| used > 10 s ago | refresh | session revoked, `invalid_grant` |
| session revoked or expired | refresh | `invalid_grant` |

The library reads the token (`TokenRequestByRefreshToken`), checks the client and then calls
`CreateAccessAndRefreshTokens` **[read]**. The decision is taken in the second call, on the locked row. Around it:

- The session is read **before** the transaction. A read inside it would need a second database connection while
  holding the first, and a full pool would lock up. If `RevokeUser` runs in between, the new refresh token belongs to
  a dead session and the access token lives at most its 10 minutes.
- `Users.Tokens` also runs before the rotation. If the service's database fails there, the client's token is unused
  and it can simply try again.
- Detecting a reuse and revoking the session are two transactions, because the session store may be another database.
  If the revoke fails the answer is 503 and the next use tries again.

### Device code

| State | Event | Result |
|---|---|---|
| any | poll < 5 s after the last one that was answered | `slow_down`, nothing changes |
| pending | approve / deny, atomic, only from pending and before expiry | approved (with a grant, steps as in Approve) / denied |
| pending | poll | `authorization_pending` |
| approved | poll | `Users.Tokens` is asked; state `used`, atomically; tokens |
| denied, used, unknown, another client's | poll | `access_denied` |
| expired, also if approved | poll | `expired_token` |

The library issues tokens for an approved code without looking at its expiry, never answers `slow_down` by itself and
does not check the requested scopes **[read]**. Storage does all three.

### TLA+ models

In `auth/oidc/spec/`, each with `.matrix` and `.mutations`:

| Model | Covers | Properties |
|---|---|---|
| `GrantApproval` | approve (code or device) against `RevokeUser`; two token requests with one code | after `RevokeUser` returned no grant from an older sign-in is live; a code gives tokens once; a second use ends the grant |
| `GrantRefresh` | the read outside and the rotation inside the transaction, retries, theft, `RevokeUser`, a failing revoke | no refresh succeeds after `RevokeUser`; a use after the window ends the grant; an honest retry within the window succeeds |
| `DeviceCode` | approve, deny, expiry, parallel polls | tokens at most once; never after deny or expiry; `slow_down` changes nothing |

Not modelled: the kit's key rotation, which has the three deployments of `auth` and its `KeyRotation` model; `Purge`,
tested on both MariaDB versions like the one in `gormstore`.

## Security rules at the front

A handler in front of the library enforces what the library leaves open. The middle column is what the library does by
itself.

| Rule | Library alone |
|---|---|
| Public clients need PKCE with `S256`; confidential clients may send it, and only `S256` | accepts a request whose method is missing, which means `plain` **[ran]** |
| The browser that started a request must finish it: `/authorize` sets a `__Host-` cookie, the request keeps its hash, `Request`, `Approve`, `Deny` and the callback compare | no such check |
| Parameter names are compared exactly; one in another spelling (`Prompt`) is ignored | matches names regardless of case, so it would see what the front did not check **[ran]** |
| Redirect URIs match exactly, except the port of a registered `http` loopback address of a public client | ignores host, scheme, user information and fragment of a loopback address **[read]** |
| The client is authenticated first, in one way only | looks the code up, and so spends it, before it looks at the client **[read]** |
| No CORS headers | reflects any origin **[ran]** |
| `Cache-Control: no-store` on every answer but discovery and keys | none; the official suite fails without it **[ran]** |
| One method table; the token endpoint takes `POST` only | accepts a refresh token in a `GET` URL **[ran]** |
| `request` and `request_uri` are refused; a repeated parameter is refused; query 16 KiB, body 64 KiB, and the contract's limits per parameter | - |
| Unknown client: 401 `invalid_client` | whatever storage returns; a plain error became a 500 **[ran]** |
| Own failures: 503 `temporarily_unavailable` with `Retry-After`, details only in the log | 500 with the error text **[ran]** |
| UserInfo for an ended grant: 401 `invalid_token` | 403 `{}` **[ran]** |

Two more rules come from the specifications:

- **`prompt=none` from a public client always answers `login_required`.** Any program on the computer can claim to be
  a loopback client (RFC 8252 section 8.6), so a person must see a page. This also is what the contract wants for
  `laptop`.
- **`reauthenticate: true`** treats every request as `prompt=login`: only a session whose sign-in is newer than the
  request can approve it. The comparison uses the session's stored time (microseconds), not the token's (seconds).

- **An `id_token_hint` of another person** than the one signed in means: sign in again (OpenID Connect Core 3.1.2.1).

`reauthenticate` and `device` exclude each other: a device code has no request in the browser that a sign-in could be
newer than.

Confidential clients (`secret_sha256` in the configuration, by basic authentication or in the body) are supported
although neither consumer is one: the official Basic plan uses nothing else.

Configuration errors stop `New`: a missing key, a key below 2048 bits, an issuer that is not an `https` origin
(`http` only for a loopback host), a client without name or `openid`, an `audience` equal to a client ID.

## Conformance

### What was run

The example service with the kit, MariaDB and `auth/gormstore`, behind a small TLS proxy, ran on k2ci on 2026-12-17
against the official suite release-v5.3.5, plans `oidcc-basic-certification-test-plan` (discovery, static client) and
`oidcc-config-certification-test-plan`: 36 modules with 1,751 conditions **[ran]**.

| Result | Modules | Meaning |
|---|---|---|
| passed | 22 | |
| warning | 6 | `server`: the library puts `client_id` into the ID token. `scope-email`, `alternate-happy-flow`: the example puts the e-mail address there. `scope-profile`, `claims-essential`: the test user has only a name, and the `claims` parameter is not supported. `acr-values`: we send no `acr` |
| review | 4 | a person must look at the page: second sign-in page (2), error page for a bad redirect URI (2). Looked at: right |
| skipped | 4 | phone, address, all scopes, unsigned request objects: not offered |
| failed | 0 | |

It takes a minute and 0.8 GB, without Docker or root. A planted bug, a code that is accepted twice, fails the run.

### How it runs

Suite `oidc-conformance` in `.labtest.yml`, script `auth/oidc/conformance/run.sh`. Every download has its SHA-256 in
`downloads.sha256`. Expected warnings and skips are in files with their reasons, so any new one fails the run, and so
does one that no longer happens. Run it before each release of the module and after each library upgrade.

No official plan covers the device code for providers; our own tests and the model do.

Passing these tests is not a certification. The OpenID Foundation lists a product as certified against a fee: 700 USD
per deployment for members according to its [fee page](https://openid.net/certification/fees/); its earlier
[fee update](https://openid.net/openid-foundation-certification-program-update-program-expansion-and-fees-increases/)
gave 3,500 USD for non-members, not confirmed for 2026. We do not plan to buy it.

## Not checked yet

- The two real consumers against this provider. Their source was read; the service's integration tests them.
- Load. `/authorize` writes a row for anyone, so a public service needs a rate limit in front.
- Whether the library behaves the same in v4. An upgrade is a separate task with a new conformance run.

## Left to the builder

File layout inside the module, names of unexported things, the wording of error descriptions, the look of the example.
