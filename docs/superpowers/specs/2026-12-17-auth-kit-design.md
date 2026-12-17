# Auth kit design (board #3)

Status: scope and both simplifications approved by the owner on 2026-12-17.

## Scope of this plan

Phase 1: passwords, e-mail codes, sessions and tokens, social login, Gin middleware (board items 1, 2, 4, 6).
Phase 2: TOTP and recovery codes, Casbin (items 3, 7). Item 5 (OIDC provider) follows phase 1
with its own spec and plan.

## Boundary with the CRUD kit (board #2)

| Topic | Board #3 said | Decision |
|---|---|---|
| Tenant | middleware puts user *and* organisation in the context | `auth` yields the user only; `tenant.Bind(resolve)` sets the tenant. `resolve` reads `auth.From(ctx)`. |
| Errors | unified 401/403 | both kits answer through `api.Fail` |
| Access | one-click scaffold integration, first sample kit | there is no project generator; access is the README snippet, and permissions attach with `crud.Resource.Use` |
| Tables | kit never touches the database | unchanged; `auth/gormstore` is optional and uses the unguarded handle |

## Simplifications against board #3

- **No UserStore.** The service finds its own user, then calls `Login(ctx, userID)`. The kit
  never creates or links accounts, so no linking policy hides in it.
- **No KeyStore.** Signing keys are in viper like every other secret here. Rotation is three
  deployments (below). No key table, no key encryption at rest to design.
- `go-jose` signs, `go-oidc` verifies. One verifier serves local keys and a remote JWKS.

## Modules

| Module | Contents |
|---|---|
| `auth` | password, e-mail codes, tokens, sessions, login limiter, middleware, JWKS, package `storetest` |
| `auth/gormstore` | MariaDB `SessionStore` |
| `auth/social` | Google, Microsoft, GitHub |
| `auth/totp`, `auth/authz` | phase 2 |

## Tokens and sessions

- Access token: JWT, ES256, 10 minutes, claims `iss aud sub sid iat exp auth_time mfa`.
- Refresh token: 256 random bits, opaque; the store keeps its SHA-256. Rotated on every use.
- A used token presented again within 10 seconds gets a new sibling token (lost response, two
  tabs). Presented later, it revokes the whole session.
- Session: absolute lifetime 30 days. `Revoke(session)` and `RevokeUser(user)`.
- The kit's `Required` and `Optional` read the session on every request, so a revoked session's access
  token stops at once. A service that only verifies accepts it until it expires, at most 10 minutes.
- Accepted risk: a thief who uses a stolen refresh token within the 10-second window gets a
  branch that reuse detection does not notice.

## Transport

- Apps: `Authorization: Bearer`; refresh token in the JSON body.
- Browsers: `HttpOnly Secure SameSite=Lax` cookies, `__Host-` prefix unless
  `auth.cookie_domain` is set. Cookie-authenticated requests pass
  `http.CrossOriginProtection`; bearer requests do not need it.
- If a request has an Authorization header, the cookie is ignored.

## Configuration

```yaml
auth:
  issuer: "https://accounts.example.com"
  audience: "example"
  access_ttl: "10m"          # optional
  session_ttl: "720h"        # optional
  cookie_domain: ""          # optional, e.g. ".example.com"
  trusted_origins: []        # optional, origins allowed to send cookie requests
  signing_key: "2026-12"     # issuing service only
  keys:                      # issuing service only
    - kid: "2026-12"
      private_key: "YOUR_ES256_PRIVATE_KEY_PEM"
  code_secret: "YOUR_RANDOM_32_BYTES_BASE64"  # only for e-mail codes
  jwks_url: ""               # verify-only services, instead of signing_key and keys
  social:
    google:    { client_id: "", client_secret: "" }
    github:    { client_id: "", client_secret: "" }
    microsoft: { client_id: "", client_secret: "", tenant: "common" }
```

Key rotation: (1) deploy with the new key added to `keys`; (2) deploy with `signing_key`
switched; (3) after `access_ttl`, remove the old key. Each step finishes on every instance
before the next starts.

After a key leaks, skip the wait: deploy without the old key at once, which signs everyone out of
their access token, not of their session. Then restart every service that verifies through
`jwks_url`. go-oidc tries its cached keys first and fetches again only for a token they do not
verify, so a running service goes on accepting tokens signed with the leaked key. The README says this.

## Login limits

Counted before the password is checked, atomically in redis: account+IP 10 per 15 minutes,
IP 100 per 15 minutes, account 100 per hour. If redis is down, login answers 503: an outage
must not remove brute-force protection.

## Social login

State, nonce and PKCE S256 live in a 10-minute `HttpOnly` cookie. The kit returns
`Identity{Provider, Subject, Email, EmailVerified, Name}`. Microsoft e-mail is never reported as
verified, because a tenant administrator can set it to any address. `returnTo` accepts local
paths only.

## E-mail codes

Added by the owner on 2026-12-17; k2app and Arbella each have their own version today.

- `Issue(ctx, account, ip)` returns a 6-digit code; the service sends the mail, because template,
  language and sender differ per service. `account` is any string, so a service with brands
  passes `"kaitu:" + email`.
- Valid for 10 minutes. Issuing again within that time returns the **same code** with a fresh 10
  minutes (from k2app: a delayed first mail stays usable) and does **not** reset the attempts.
- 5 wrong attempts kill a code; issuing again then gives a new code with a fresh count. Per account: 5 issues per hour
  and 30 checks per day. Per IP: 20 issues and 60 checks per hour. Per account and IP: 10 checks per day, a third of the
  account's, so that one address cannot use them up (`auth/spec/CodeLimits.tla`). redis down: 503.
- The handlers bind a code to the account as it was (ID, login, address, password hash): when one of them changes, the
  code is dead. `SetPassword` sets a new password with a code and ends every session (`auth/spec/PasswordReset.tla`).
- A used code is accepted once more, two times in total, within 10 seconds (double click, lost
  response). Issuing after use gives a new code and ends that window at once.
- redis holds a random nonce, not the code: the code is an HMAC of account and nonce under
  `auth.code_secret`. A redis dump gives no codes.
- Known cost: someone with several addresses can use up a stranger's limits and block e-mail login for that address for
  up to a day. Other login methods are unaffected.
