# OIDC Provider Kit Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A module `auth/oidc` that makes a service using the `auth` kit an OpenID provider for a shared laptop's login screen and a command-line tool.

**Architecture:** A strict HTTP front, then `op.Provider` of zitadel/oidc, then GORM storage inside the module. Every approval creates a session in `auth.SessionStore`, so ending a user's sessions ends the grants. The service supplies claims through two functions and owns the pages.

**Tech Stack:** Go 1.26.0, `github.com/zitadel/oidc/v3` v3.55.1, Gin, GORM, MariaDB 10.6 and 11.8, viper, TLA+/TLC, OpenID conformance suite release-v5.3.5.

**Spec:** `docs/superpowers/specs/2026-12-17-oidc-provider-design.md`. Read it first; its state tables are the requirements.

## Global Constraints

- No code before the owner approved the spec and this plan. No push to master: it publishes.
- Starts after board #5 (branch `kit-gaps`) is in master: there `Kit.Required` and `Kit.Optional` read the session, and `RequireLive` is gone. This plan does not change `auth`.
- The repository is public: no names, domains or people of a consumer. Use `laptop`, `cli`, `accounts.example.com`.
- Lifetimes: request 10 min, code 60 s, access and ID token 10 min, device code 10 min, poll interval 5 s, refresh retry window 10 s, grant `auth.session_ttl` with `offline_access`, else 21 min. These are constants.
- Limits in bytes: query 16384, body 65536, `state` and `nonce` 512, `login_hint` 256, `scope` 1024, `redirect_uri` 2048, `prompt` 64, `acr_values` 512, `code_challenge` 43 to 128.
- The database holds only SHA-256 of codes, refresh tokens, device codes and browser cookies.
- Tests run on k2ci through labtest, never on the Mac: `test_run(path=<worktree>, suites="kits kits-10.6", args="auth/oidc")`. Below this is **run kits**; `-- -run X` selects a test. On the Mac only `go build` and `go vet`.
- TDD: every test is seen failing first. Commit after every task; messages in English, without attribution lines.

## Review Focus

| # | Input or failure | Expected | Pinned in |
|---|---|---|---|
| 1 | The person opens two sign-in pages of two programs in one browser | both complete: the browser cookie is kept, not replaced | Task 3 |
| 2 | The person signs in on the page after the request expired | `Approve` answers 410 and the page can say "start again in the program"; no 500 | Task 4 |
| 3 | The service's database is down during a refresh | 503, and the same refresh token works afterwards | Task 6 |
| 4 | A user code typed in lower case, without dash or with spaces | found | Task 7 |
| 5 | An instance still has the old key list during a key rotation | tokens verify at every step of the three deployments | Task 1 |

## Files

| File in `auth/oidc/` | Responsibility |
|---|---|
| `go.mod`, `doc.go`, `README.md`, `oidc_config.yml` | module, package comment, guide, template |
| `config.go` | read and validate `auth.oidc.*`, clients, RSA keys |
| `provider.go` | `New`, `Mount`, discovery document, wiring of the library |
| `front.go` | the strict handler in front of the library |
| `client.go` | `op.Client` from a configured client, scope matching |
| `request.go` | authorization requests: storage, `Request`, `Approve`, `Deny` |
| `grant.go` | `Grant`, creating and ending grants, code exchange, claims |
| `refresh.go` | refresh token rotation |
| `device.go` | device codes: storage, `Device`, `ApproveDevice`, `DenyDevice` |
| `resource.go` | UserInfo, `Required`, `From`, revocation |
| `tables.go` | rows, `Migrate`, `Purge` |
| `spec/` | `GrantApproval`, `GrantRefresh`, `DeviceCode` (`.tla`, `.matrix`, `.mutations`) |
| `example/` | a small service; also the target of the conformance run |
| `conformance/` | runner script, TLS proxy, suite configuration, expected results |

Each source file has its `_test.go`. Tests drive the HTTP endpoints of a provider on a real database; `harness_test.go`
(Task 1) opens the database like `auth/gormstore/store_test.go`.

---

### Task 1: Module, configuration, discovery and keys

**Files:** Create `go.mod`, `doc.go`, `oidc_config.yml`, `config.go`, `client.go`, `provider.go`, `tables.go`, `harness_test.go`, `config_test.go`, `provider_test.go`. Modify `go.work` (`./auth/oidc`), `scripts/kit-test.sh` (`ALL`: add `auth/oidc`), `CLAUDE.md` (key table: `auth/oidc` reads `auth.oidc.*`, the issuer from `auth.issuer`).

**Interfaces:**
- Consumes: `auth.SessionStore`, `auth.Session`.
- Produces: `New`, `Migrate`, `Mount`, `Users`, `Grant`, `TokenClaims`, `ErrDenied` as in the spec; `type client struct{ID, Name, SecretSHA256, Audience string; RedirectURIs, Scopes []string; Reauthenticate, Device bool}` implementing `op.Client`; `func (c *client) grant(requested []string) []string` (scopes); in tests `newEnv(t, opts...) *env` with `env.op`, `env.kit`, `env.db`, `env.router`, `env.clock` (settable time), `env.users` (programmable `Users`).

- [ ] **Step 1: Write the failing tests**
  - `TestNew_ConfigErrors`, a table of configuration change and exact text in the error: missing `auth.oidc.login_url`, `auth.oidc.signing_key`, `auth.oidc.clients` → `<key> is required`; `device: true` without `auth.oidc.device_url`; signing key not in `keys`; an RSA key of 1024 bits; an EC key; issuer `http://accounts.example.com` and issuer with a path; duplicate client ID; client without `name`; client without `openid`; `audience` equal to a client ID; a scope `*`; `secret_sha256` that is not 64 hex digits. `http://localhost:8080` as issuer is accepted.
  - `TestDiscovery_Golden`: the whole JSON document. `grant_types_supported` is `["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"]`, `response_types_supported` `["code"]`, `code_challenge_methods_supported` `["S256"]`, `id_token_signing_alg_values_supported` `["RS256"]`, `claims_parameter_supported`, `request_parameter_supported` and `request_uri_parameter_supported` `false`; no `introspection_endpoint`, `end_session_endpoint` or `registration_endpoint`. Without a device client the device endpoint and grant are absent.
  - `TestScopes_Match`: registered `org:*`, requested `org:1` → granted; `org:` → dropped; `organisation` → dropped; `facts` on a client without it → dropped.
  - `TestKeys_ThreeDeployments`: two instances before, during and after each step; a token signed by either verifies with the key set of the other.
- [ ] **Step 2: Run kits; expect FAIL** (does not compile)
- [ ] **Step 3: Implement.** Grants of a client: code if it has redirect URIs, refresh if it has `offline_access`, device if `device`. `op.NewProvider` with `op.StaticIssuer`, `op.WithCORSOptions(nil)`, a `CryptoKey` from `crypto/rand`. Discovery is our own struct, not the library's handler. Storage methods of later tasks return `errors.ErrUnsupported`.
- [ ] **Step 4: Run kits; expect PASS** on both versions
- [ ] **Step 5: Commit** `feat(auth/oidc): configuration, discovery document and key set`

---

### Task 2: TLA+ models

Before the code they describe, so that a counter-example changes the design and not the code.

**Files:** Create `spec/GrantApproval.*`, `spec/GrantRefresh.*`, `spec/DeviceCode.*`. Modify the model list in `auth/README.md` only if `kit-gaps` is merged; otherwise list them in `auth/oidc/README.md`.

**Interfaces:** Produces the order of steps that Tasks 4, 6 and 7 must follow.

- [ ] **Step 1: Use the `formal-verify` skill.** Header of each model: source lines, commit read, the library's call order for v3.55.1, assumptions.
- [ ] **Step 2: `GrantApproval`.** Steps: read S1, create S2, read S1 again, attach the grant; two token requests (consume the code; read the session; issue); `RevokeUser`. Properties `NoGrantAfterRevoke`, `CodeOnce`, `ReuseEndsGrant`. Planted bugs: no second read; second read before the creation; consume without lock; reuse refused but the grant not ended; attach without the condition on `grant_id`.
- [ ] **Step 3: `GrantRefresh`.** Steps: read token and session outside; rotate inside; revoke on reuse as its own step that may fail; `RevokeUser`; honest client with lost answers; a thief. Properties `NoRefreshAfterRevoke`, `LateReuseEndsGrant`, `HonestRetrySucceeds`. Planted bugs: decision on the unlocked read; window measured after the lock; a failed revoke answered as success; session never read.
- [ ] **Step 4: `DeviceCode`.** Steps: approve (with its session), deny, poll, expire, two pollers. Properties `IssuedOnce`, `NeverAfterDenyOrExpiry`, `SlowDownChangesNothing`. Planted bugs: the library's order (approved before expiry); take without lock; approve from any state; `slow_down` moves the poll time.
- [ ] **Step 5: Run** `bash <formal-verify>/scripts/tlc-matrix.sh "$PWD/auth/oidc/spec/<Name>.matrix"` and the mutation script for each. Expected: no violation, every reach shown, all mutations DETECTED. Record sizes and state counts in the README.
- [ ] **Step 6:** If a property fails, change the spec document first and tell the owner when behaviour changes.
- [ ] **Step 7: Commit** `test(auth/oidc): models of approval, refresh and device code`

---

### Task 3: The front and `/authorize`

**Files:** Create `front.go`, `request.go`, `front_test.go`, `request_test.go`. Modify `provider.go`, `tables.go` (`oidc_requests`).

**Interfaces:**
- Consumes: `client.grant`.
- Produces: `func (p *Provider) front(next http.Handler) http.Handler`; `type call struct{arrived time.Time; browser [32]byte; grant *Grant; claims TokenClaims}` in the request context, read with `callFrom(ctx) *call`; `func (p *Provider) loadRequest(c *gin.Context, id string) (*requestRow, error)`, which checks browser and expiry; `Request`.

- [ ] **Step 1: Write the failing tests**
  - `TestFront_Rules`, a table of request → status, `error`: `GET /oauth/token` → 405 with `Allow: POST`; `client_id` twice → 400 `invalid_request`; query of 16385 bytes → 400; body of 65537 bytes → 413; `access_token` or `refresh_token` in a URL → 400; `state` of 513 bytes → 400 without redirect; `grant_type` `client_credentials` and the JWT bearer type → 400 `unsupported_grant_type`; `/oauth/introspect`, `/end_session` → 404; unknown client at the token endpoint → 401 `invalid_client`; database closed → 503 `temporarily_unavailable` with `Retry-After`, and the body does not contain the database's error.
  - `TestFront_Headers`: `Cache-Control: no-store` on every endpoint but discovery and keys; with `Origin: https://evil.example` no `Access-Control-` header anywhere.
  - `TestAuthorize_PKCE`: public client without challenge, with method `plain`, with a missing method → redirect with `invalid_request`; confidential client without challenge → accepted; with `plain` → refused.
  - `TestAuthorize_RequestObject`: `request` → `request_not_supported`, `request_uri` → `request_uri_not_supported`.
  - `TestAuthorize_RedirectURI`: not registered → 400 page, no redirect; `http://127.0.0.1:5555/callback` for a client registered without port → accepted; `http://localhost:5555/callback` → refused.
  - `TestAuthorize_Browser`: the redirect goes to `login_url?request=<id>` and sets `__Host-oidc-browser` (`Secure; HttpOnly; SameSite=Lax; Path=/`); a second `/authorize` with the cookie keeps its value and **both** requests load (Review Focus 1); `Request` without the cookie, or with another one → 404.
  - `TestRequest_SignIn`, a table: guest; signed in; `prompt=login`, `max_age=0` and `reauthenticate` with a session older than the request → `SignIn` true, newer → false; `max_age=60` with a session of 59 s and 61 s. `Silent` only for `prompt=none`.
- [ ] **Step 2: Run kits; expect FAIL**
- [ ] **Step 3: Implement.** The front buffers the library's answer (they are small) and rewrites errors: 5xx → 503 body, UserInfo 403 → 401 with `WWW-Authenticate: Bearer error="invalid_token"`. At `/authorize` an own failure redirects with `server_error`.
- [ ] **Step 4: Run kits; expect PASS**
- [ ] **Step 5: Commit** `feat(auth/oidc): strict front and authorization requests`

---

### Task 4: Approval, code exchange and claims

**Files:** Create `grant.go`, `grant_test.go`. Modify `request.go`, `tables.go` (`oidc_grants`).

**Interfaces:**
- Consumes: `loadRequest`, `callFrom`; step order of `GrantApproval`.
- Produces: `Approve`, `Deny`; `func (p *Provider) createGrant(ctx context.Context, browserSession string, g Grant, attach func(tx *gorm.DB, grantID string) (bool, error)) error` (spec, "Approve", steps 2 to 5; Task 7 uses it too); `func (p *Provider) liveGrant(ctx context.Context, id string) (*Grant, error)` (nil if the session ended); `func (p *Provider) endGrant(ctx context.Context, id string) error`.

- [ ] **Step 1: Write the failing tests**
  - `TestCodeFlow_Golden` for `laptop` and `cli`: decoded header and claims of ID and access token, with exact key sets from the spec. ID token `aud` `["cli"]`, access token `aud` `["cli","api"]`; `nonce`, `auth_time`, `at_hash`, `c_hash` right; a refresh token only with `offline_access`.
  - `TestTokens_ReservedClaim`: `Users.Tokens` returning `sub` or `aud` → 503, the log names the claim.
  - `TestApprove_Refusals`: no principal → 401; session too old → 401; request expired → 410 (Review Focus 2); approved twice → 409; `Users.Tokens` returns `ErrDenied` → 403 and no new session.
  - `TestApprove_Silent`: confidential client signed in → redirect with code; guest → redirect with `login_required`; public client, signed in → `login_required`.
  - `TestDeny`: redirect with `access_denied` and `state`; a later `Approve` → 409.
  - `TestCode_Reuse`: second redemption → `invalid_grant`; the first access token then gets 401 at UserInfo and the refresh token `invalid_grant`.
  - `TestCode_Parallel`: 20 at once → at most one 200, and the grant has ended.
  - `TestCode_Checks`: 61 s later, wrong verifier, other redirect URI, other client → `invalid_grant`.
  - `TestApprove_SessionEndsMeanwhile`: a store wrapper runs `RevokeUser` before `CreateSession` and, in a second case, after it: no live session of the user is left in either.
- [ ] **Step 2: Run kits; expect FAIL**
- [ ] **Step 3: Implement.** `AuthRequestByCode` consumes the code under the row lock. `jti` is `<grant ID>.<rand.Text()>`. The expiry of an access token counts from `call.arrived`. `GetAudience` returns client and audience until `GetPrivateClaimsFromRequest` ran, then the client alone. `DeleteAuthRequest` does nothing; `Purge` deletes.
- [ ] **Step 4: Run kits; expect PASS.** Compare the order of steps with `GrantApproval` and update its source lines.
- [ ] **Step 5: Commit** `feat(auth/oidc): approval creates a session; code exchange`

---

### Task 5: UserInfo, `Required` and revocation

**Files:** Create `resource.go`, `resource_test.go`.

**Interfaces:**
- Consumes: `liveGrant`, `endGrant`.
- Produces: `Required`, `From`.

- [ ] **Step 1: Write the failing tests**
  - `TestUserInfo`: GET and POST, token in header or body; `sub` plus the map of `Users.UserInfo`; `ErrDenied` → 401; own failure → 503; a returned `sub` → 503.
  - `TestRequired`: right audience → handler runs and `From` gives the grant; token for another audience, an **ID token** of the same client, an `auth` kit token, an expired one → 401; session store down → 503.
  - `TestKitRefusesOIDCToken`: an OIDC access token at `kit.Required()` → 401, also when `auth.audience` equals the client ID.
  - `TestEndings`, a table of `Kit.RevokeUser`, `Kit.Revoke(grant.ID)`, `/revoke` with the refresh token, `/revoke` with the access token: UserInfo, `Required` and refresh all refuse at once. Logout of the browser session: all three still work.
  - `TestRevoke_Foreign`: a token of another client, an unknown token → 200 and nothing ended.
- [ ] **Step 2: Run kits; expect FAIL**
- [ ] **Step 3: Implement**
- [ ] **Step 4: Run kits; expect PASS**
- [ ] **Step 5: Commit** `feat(auth/oidc): userinfo, resource middleware, revocation`

---

### Task 6: Refresh tokens

**Files:** Create `refresh.go`, `refresh_test.go`. Modify `tables.go` (`oidc_refresh_tokens`).

**Interfaces:** Consumes `liveGrant`, `endGrant`, `callFrom`; step order of `GrantRefresh`.

- [ ] **Step 1: Write the failing tests**
  - `TestRefresh`: new tokens, same `auth_time`, `amr`, scopes and audience; `Users.Tokens` is asked again; no `nonce` and `c_hash`.
  - `TestRefresh_Window`: the used token after 9.9 s → 200; after 10.1 s → `invalid_grant` and the newest token is dead too.
  - `TestRefresh_Lifetime`: day 29 → 200, day 31 → `invalid_grant`, although refreshed daily.
  - `TestRefresh_ServiceDown`: `Users.Tokens` fails → 503; 60 s later the **same** token → 200 (Review Focus 3).
  - `TestRefresh_Denied`: `ErrDenied` → `invalid_grant`; when `Users.Tokens` allows again, the token works.
  - `TestRefresh_RevokeFails`: late reuse while the session store fails → 503; with the store back, the next reuse ends the grant.
  - `TestRefresh_OtherClient`: → `invalid_grant`, the token stays unused.
  - `TestRefresh_SmallPool`: 20 parallel refreshes of 20 grants with `SetMaxOpenConns(2)` finish within 10 s.
  - `TestRefresh_AgainstRevokeUser`: 50 rounds in parallel on both MariaDB versions; afterwards no refresh token of the user works.
- [ ] **Step 2: Run kits; expect FAIL**
- [ ] **Step 3: Implement.** `TokenRequestByRefreshToken` reads token, grant and session and calls `Users.Tokens`; `CreateAccessAndRefreshTokens` decides on the locked token row, the first statement of its transaction.
- [ ] **Step 4: Run kits; expect PASS.** Compare with `GrantRefresh`, update its source lines.
- [ ] **Step 5: Commit** `feat(auth/oidc): refresh tokens`

---

### Task 7: Device code

**Files:** Create `device.go`, `device_test.go`. Modify `tables.go` (`oidc_device_codes`).

**Interfaces:**
- Consumes: `createGrant`, `client.grant`; step order of `DeviceCode`.
- Produces: `Device`, `ApproveDevice`, `DenyDevice`.

- [ ] **Step 1: Write the failing tests**
  - `TestDevice_Flow`: response has `interval` 5, `expires_in` 600, `user_code` matching `^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`; poll → `authorization_pending`; approve; poll → tokens with the approver's `auth_time` and `amr`, ID token without `nonce`, access token `aud` `["cli","api"]`; next poll → `access_denied`.
  - `TestDevice_UserCodeForms`: lower case, without dash, with spaces → found (Review Focus 4); unknown → 404.
  - `TestDevice_SlowDown`: polls at 0 s, 3 s, 5 s → pending, `slow_down`, pending; an approved code polled too early is still there 5 s later.
  - `TestDevice_Endings`: denied → `access_denied`; expired → `expired_token`, also when approved; unknown or another client's → `access_denied`; approve after deny, deny after approve → 409; approve after expiry → 410.
  - `TestDevice_Parallel`: 20 polls of an approved code → exactly one 200.
  - `TestDevice_Scopes`: `org:1` and unknown scopes are dropped for `cli`; a client without `device` → `unauthorized_client`.
  - `TestDevice_RevokeUser`: after approval and before the poll → no tokens.
- [ ] **Step 2: Run kits; expect FAIL**
- [ ] **Step 3: Implement.** One transaction on the locked row decides in the order: unknown or other client, `slow_down`, expired, denied or used, pending, approved → used. The library's state type has no field for the grant, so it travels in `call.grant`. `oidc.ErrSlowDown` is returned as such. A user code that is already taken (1 in 25.6 billion per active code) ends as 503 and the client starts again: the library draws the code itself and v3.55.1 does not try a second one.
- [ ] **Step 4: Run kits; expect PASS.** Compare with `DeviceCode`, update its source lines.
- [ ] **Step 5: Commit** `feat(auth/oidc): device authorization grant`

---

### Task 8: Purge

**Files:** Modify `tables.go`. Create `purge_test.go`.

- [ ] **Step 1: Write the failing tests**
  - `TestPurge_Keeps`: rows that expired before go, with their refresh tokens; live grants and rows that expired later stay.
  - `TestPurge_AgainstTraffic`: `Purge` in a loop while 10 workers authorize, approve, exchange and refresh; no request fails. On both versions.
- [ ] **Step 2: Run kits; expect FAIL**
- [ ] **Step 3: Implement** `Purge` at READ COMMITTED, refresh tokens before grants, as in `auth/gormstore/store.go`.
- [ ] **Step 4: Run kits; expect PASS**
- [ ] **Step 5: Commit** `feat(auth/oidc): purge`

---

### Task 9: Example service and the official tests

**Files:** Create `example/main.go`, `conformance/run.sh`, `conformance/proxy/main.go`, `conformance/config.json`, `conformance/expected-warnings.json`, `conformance/expected-skips.json`. Modify `.labtest.yml`.

**Interfaces:** Consumes the public surface only. The example has sign-in, continue and device pages, one user from flags, sessions in `auth/gormstore`, and clients from a configuration file.

- [ ] **Step 1: Write the example** and run it on the Mac against the development database. In a browser: sign in to a loopback client, continue without password, cancel, approve a device code, then "sign out everywhere" and see UserInfo refuse. Note what was seen.
- [ ] **Step 2: Write `run.sh`:**
  1. Download into `~/.cache/qtoolkit-oidc-conformance` with the version in each file name. Every download has its SHA-256 in the script and is checked before it is unpacked:
     - suite: the last layer of `registry.gitlab.com/openid/conformance-suite:release-v5.3.5`, `sha256:2e05ea286c72d2dc5c298c6cfe1421abe585ed2d29bce2d9359ebf6bf03dff10` (anonymous pull token; contains `fapi-test-suite.jar`);
     - MongoDB 7.0.14 for debian12, `62c4bcf5e2fa7a6154ef9cbd170cc0fa480c29752dab3e3059458170c19e47ef`;
     - the suite's `scripts/` directory at tag release-v5.3.5, including `certs-keys/`;
     - `pip.pyz` and, with `--require-hashes`, `httpx` and `pyparsing` in exact versions (k2ci's Python has no `venv`).
  2. Stop with a clear text if 8080, 8443, 8444, 9443 or 27017 is in use.
  3. Start MongoDB, the example on a loopback port, the proxy and `java -jar fapi-test-suite.jar --spring.profiles.active=dev --server.port=8080`. The proxy has a certificate made at start, takes 8443 and 8444 to the suite with `X-Forwarded-*`, and 9443 to the example. `localhost.emobix.co.uk` resolves to 127.0.0.1.
  4. Run `run-test-plan.py --no-parallel --expected-failures-file … --expected-skips-file …` for `oidcc-basic-certification-test-plan[server_metadata=discovery][client_registration=static_client]` and `oidcc-config-certification-test-plan`, with `CONFORMANCE_SERVER=https://localhost.emobix.co.uk:8443/` and `CONFORMANCE_DEV_MODE=1`. Export the results to `.labtest-out/`.
- [ ] **Step 3: Write `config.json`:** alias `qtk`, two clients with basic authentication and one with the secret in the body; browser steps for `/signin*`; for `oidcc-ensure-registered-redirect-uri` and `oidcc-ensure-request-object-with-redirect-uri` an override that expects the error page. Secrets are example values.
- [ ] **Step 4: Add the suite** `oidc-conformance` to `.labtest.yml`: `needs: [mariadb, redis]`, a `group` of its own so that two runs do not meet on the ports, `mem: 2G`, `cpus: 4`, `timeout: 20m`.
- [ ] **Step 5: Run it.** Expected: 35 Basic modules and 1 Config module, 0 failures; warnings at most in the six modules the spec names, skips only in the four it names. Put each remaining one with its reason into the expected files.
- [ ] **Step 6: Prove that the run can fail:** let the example accept a code twice; `oidcc-codereuse` fails and the suite exits 1. Undo.
- [ ] **Step 7: Look at the four screenshots** marked REVIEW in the exported results and write down what they show.
- [ ] **Step 8: Commit** `test(auth/oidc): example service and official conformance run`

---

### Task 10: Guide and release preparation

**Files:** Create `README.md`. Modify the module list in the repository's `README.md`, `auth/README.md` (one line that points here), `docs/superpowers/specs/2026-12-17-oidc-provider-design.md` (status, results).

- [ ] **Step 1: Write the README:** the integration from the spec, compiled as `ExampleNew`; what the service must do itself (device page, rate limits, `Purge`, `RevokeUser` after a password change); key generation `openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048` and rotation; how to run the official tests; models with sizes; differences from a strict reading of the specifications (spec, rows 11 to 16).
- [ ] **Step 2: Run everything:** `kits`, `kits-10.6`, `go`, `oidc-conformance`, the three models with their mutations. `auth/oidc/go.mod` names the published `auth` with the changes of board #5, because `go` runs with `GOWORK=off`.
- [ ] **Step 3: Security review**, as the project's rules ask for authentication code. A finding counts with a failing test.
- [ ] **Step 4: Commit** `docs(auth/oidc): guide`
- [ ] **Step 5: Report to the owner:** what changed, how it was verified, what was not. Merging and publishing wait for the owner's word.

---

## Acceptance per task

| Task | What can be seen |
|---|---|
| 1 | discovery document and key set from a running provider; wrong configuration stops the start with the key's name |
| 2 | three models without violation, every planted bug found |
| 3 | a program's link opens the service's sign-in page; hostile requests are refused |
| 4 | `laptop` signs in and gets exactly the agreed claims |
| 5 | kick-out ends every program at once |
| 6 | `cli` stays signed in for 30 days, a stolen token ends the grant |
| 7 | `cli` signs in on a machine without a browser |
| 8 | old rows go while traffic runs |
| 9 | official test report with 0 failures |
| 10 | another developer can integrate from the README |

Order: 1 → 2 → 3 → 4, then 5, 6, 7 in any order, then 8 → 9 → 10.

After release, in the consuming service and not part of this plan: the two decisions in the spec's conflict table, the
pages, and a run with the real laptop and the real command-line tool.
