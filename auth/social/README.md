# auth/social

Google, Microsoft and GitHub login for Gin. Configuration: `social_config.yml`.

```go
err := social.Mount(r, func(c *gin.Context, id social.Identity, returnTo string) {
    // find or create the user by (id.Provider, id.Subject), then log in and redirect to returnTo
})
```

Routes: `GET /auth/social/:provider` (optional `?returnTo=/path`) and `/auth/social/:provider/callback`.

- State, nonce and a PKCE S256 verifier live in a 10-minute `HttpOnly`, `SameSite=Lax` cookie, cleared on the callback. Over https it is `__Host-auth_social` (`Path=/`), so a sibling subdomain cannot plant one; over http (local development) it is `auth_social`.
- `Identity.Email` is only a candidate unless `EmailVerified`. Microsoft is never verified. GitHub reports its primary, verified address, else none.
- Use `(Provider, Subject)` as the key, not the e-mail. The subject is the `sub` of Google, the numeric id of GitHub and `tid:oid` of Microsoft (73 characters), whose `sub` differs for every client id.
- **Google is authoritative for an address, and a service may sign the person in to the existing account of that address, only when `EmailVerified` and (the address ends in `@gmail.com` or `HostedDomain` is set).** `HostedDomain` is the `hd` claim, the Workspace or Cloud domain of the user; it may differ from the e-mail's domain, so test that it is set, not that it matches ([Google](https://developers.google.com/identity/gsi/web/guides/verify-google-id-token)). For any other Google address, and for Microsoft and GitHub, a verified address does not prove present ownership (a lapsed domain may belong to someone else now): link an existing account only after the user proved it, by signing in to it or entering a code mailed to its stored address.
- `returnTo` accepts local paths only; anything else becomes `/`.
- A provider that does not answer within 8 s, or answers 5xx, gives 503; any rejected login gives 401.
- Microsoft `tenant`: `common` (default), `organizations` (work and school accounts only), `consumers` (personal accounts only) or a tenant GUID. A domain name is refused: tokens name their tenant by id.
