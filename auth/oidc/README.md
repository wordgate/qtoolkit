# auth/oidc

Makes a service that signs people in with the `auth` kit an OpenID provider: "sign in with our account" for other
programs, such as a desktop tool, a command line or a web application. The protocol is
[`zitadel/oidc`](https://github.com/zitadel/oidc) v3 behind a strict front; grants are sessions of the `auth` kit.

| A program gets | How |
|---|---|
| a sign-in | authorization code, with PKCE `S256` (required for programs on a person's computer) |
| to stay signed in, 30 days from the sign-in or as long as it is used | scope `offline_access`: refresh tokens, each good for one use |
| a sign-in without a browser of its own | device code |
| who the person is | ID token and `/userinfo` |
| your API | an access token that `op.Required(audience)` accepts |

`example/` is a service with all the pages: run `go run ./example -h`.

## Integration

Configuration: `oidc_config.yml`. `auth.issuer` and `auth.session_ttl` are shared with the `auth` kit. Then
(`example_test.go` has this as compiled code):

```go
sessions := gormstore.New(db)              // already there for the auth kit
kit, err := auth.New(sessions)

op, err := oidc.New(db, sessions, oidc.Users{Tokens: tokens, UserInfo: userInfo})
err = op.Migrate()                         // oidc_requests, oidc_grants, oidc_refresh_tokens, oidc_device_codes
op.Mount(router)                           // at the root of the issuer
```

- **`Tokens(ctx, grant)`** runs before every token is issued, also on refresh, and returns your claims for the ID token
  and the access token. Return `oidc.ErrDenied` for somebody who may not use the program; any other error is a 503, and
  the program tries again with the same code or token. It may run more than once for one request: it must only read.
- **`UserInfo(ctx, grant)`** returns the claims of `/userinfo` except `sub`.
- Claims of the kit (`sub`, `aud`, `scope`, `auth_time` and so on) in your maps are an error.
- `grant.Scopes` are the granted scopes. What `email`, `org:7` or any other name means is up to you.

**The sign-in page** is opened with `?request=<id>`:

```go
router.GET("/signin", kit.Optional(), func(c *gin.Context) {
	req, err := op.Request(c, c.Query("request"))
	switch {
	case err != nil:
		api.Fail(c, err)               // 404 another browser, 410 after 10 minutes, 409 answered
	case req.Silent:
		approve(c)                     // the program asked for no page: it gets its answer either way
	case req.SignIn:
		render(c, "password", req)     // sign in with the auth kit, then come back here
	default:
		render(c, "continue", req)     // "Continue to <ClientName>?", posts /signin/approve
	}
})
router.POST("/signin/approve", kit.Required(), approve) // op.Approve(c, id, nil, "pwd"), then redirect to what it returns
```

`op.Deny` is for a cancel button. The page can add scopes to the approval, for example `org:7` after the person picked
that school: `op.Approve(c, id, []string{"org:7"}, "pwd")`. They join the scopes the program asked for, and each must be
one the client is registered for, or `Approve` fails with a plain error (a server error, 500: the page is wrong, not the
person) and the request stays open. The last arguments of `Approve` say how the person signed in (`pwd`, `otp`, `mfa`;
RFC 8176) and become the claim `amr`.

**The page for device codes** does the same with `op.Device`, `op.ApproveDevice` and `op.DenyDevice`.

**Your own API** for programs: `router.GET("/api/me", op.Required("api"), h)`, where `api` is the `audience` of the
client, and `oidc.From(ctx)` is the grant. `kit.Required()` refuses these tokens, and this refuses the kit's.
An API whose protocol has its own error format calls `op.Verify(r, "api")` instead: it answers nothing and returns
the grant, `oidc.ErrInvalidToken` (where `Required` answers 401), or another error when the sessions cannot be read
(where `Required` answers 503).

## What the service must do itself

- **The device page shows the program's name and waits for a click**, also when the code came with the address.
  Otherwise a link is enough to sign in somebody else's device.
- **Limit the attempts** at the device page per person, for example with `auth.Limiter`: a user code has 8 letters.
  Limit `/authorize` and `/device_authorization` per address, in the proxy or a middleware: each request stores a row,
  for anybody.
- **The "continue" page shows the program's name.** Any program on a person's computer can claim to be a public client.
- **End the sessions after a password or an e-mail address changed**, as `auth/README.md` says: `kit.RevokeUser` ends the
  programs' access too.
- **Run `op.Purge(ctx, before)`** from a daily job, next to the one of `gormstore`, with a time some days ago.
- Keep the database's default isolation, REPEATABLE READ, for the session store. With READ COMMITTED a `RevokeUser` can
  miss a grant that is created at the same moment.
- Serve the issuer over https, and keep query strings of `/signin`, `/device` and `/authorize/callback` out of logs.

## Grants are sessions

Every approval creates a session in the `auth.SessionStore`, and the grant has its ID.

- `kit.RevokeUser(userID)` ends every program of the person, `kit.Revoke(grant.ID)` one of them. A logout in the
  browser ends none. A program ends its own grant at `/revoke`, with either token.
- Refresh, code exchange, `/userinfo` and `op.Required` read the session each time and stop at once. A service that
  only checks the signature accepts an access token until it expires, at most 10 minutes.
- With `offline_access` a grant lives until `auth.session_ttl` after the **sign-in**, otherwise 21 minutes.
- For a client with `idle_ttl` it lives that long after its last refresh, and until the first one after the approval.
  There is no total limit. Calling the API or `/userinfo` with an access token is no use in this sense. If the end
  cannot be stored the refresh answers 503, and the program tries again with the same token; such a try can count as
  a use. A refresh that arrives before the end succeeds, also if it is answered after it. A shorter `idle_ttl` does not
  bring forward an end that is already stored.
  Each refresh stores a row that `Purge` deletes only with its grant, so a grant in use keeps growing: up to 144 rows a day.
- A code that is used twice, and a refresh token that is used again later than 10 seconds after its first use, end the
  grant: somebody has copied it. A retry within 10 seconds gets new tokens.

## Clients

| | Public (no `secret_sha256`) | Confidential |
|---|---|---|
| For | a program on a person's computer | a server |
| Proves itself | PKCE, required | its secret, by basic authentication or in the body; PKCE optional |
| Redirect URI | exact; an `http` loopback address matches on any port | exact |
| `prompt=none` | always `login_required` | works |

`reauthenticate: true` asks for a new sign-in on every request, for shared computers.

## Keys

`openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048` makes a key. These are RSA keys of their own, not those
of `auth.keys`. Rotation takes three deployments, each finished on every instance before the next: add the new key to
`keys`; switch `signing_key` to it; after 10 minutes remove the old key. **A leaked key:** deploy without it at once.
Programs keep their refresh tokens, and other services must fetch `/keys` again.

## Differences from a strict reading of the specifications

- Not offered: implicit and hybrid flows, request objects, the `claims` parameter, dynamic registration,
  introspection, `end_session`, opaque access tokens.
- A refresh that asks for fewer scopes is accepted, and the answer has the scopes of the grant and says so.
- A repeated parameter, parameters in the URL of any endpoint but `/authorize`, and too long values are refused. A
  parameter name in another spelling (`Prompt`) is ignored.
- There are no CORS headers: a program inside a web page needs a server of its own.

## Tests

`kits` and `kits-10.6` run the tests on MariaDB 11.8 and 10.6. `oidc-conformance` runs the official tests of the
OpenID Foundation, plans Basic OP and Config OP, against `example/`: run it before a release and after an upgrade of the
library. `conformance/expected-*.json` lists the accepted warnings and skips with their reasons; anything else fails.
Passing is not a certification, which costs a fee. There is no official plan for device codes of a provider.

TLA+ models of the parts where requests race, as in `auth/README.md`. TLC tries every order of the modelled steps at
the small sizes in the `.matrix` file, and the `.mutations` file lists bugs that the properties must catch. A model is
a description by hand, not the code: change it with the code, then run both commands.

| Model | What it checks |
|---|---|
| `spec/GrantApproval` | After `RevokeUser` no grant of an older sign-in is live, also one that was being approved. A request gets one grant. A code gives tokens once and only while the grant is live, and a second use ends the grant. A code that the callback replaced gives no tokens and ends nothing. |
| `spec/GrantRefresh` | No refresh succeeds after the grant has ended. A use after the window ends the grant, a retry within it gets a working token, even if it waits for the lock. With `idle_ttl`, a grant that is used in time is neither refused nor purged, an unused one ends, no end moves back, and that of a revoked session does not move, also when a refresh fails half-way or meets either `Purge`. |
| `spec/DeviceCode` | A device code gives tokens at most once, never after a denial or the expiry. A poll that came too early, and no other, is told to slow down and changes nothing. |

```sh
bash <formal-verify>/scripts/tlc-matrix.sh "$PWD/auth/oidc/spec/DeviceCode.matrix"
python3 <formal-verify>/scripts/mutate.py "$PWD/auth/oidc/spec/DeviceCode.mutations"
```

The reasons for all this are in `docs/superpowers/specs/2026-12-17-oidc-provider-design.md`.
