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
- **`EmailVerified` is not enough to attach a login to an existing account by e-mail.** It says the provider checked the address once; it does not say the person still owns it (a Google account with a non-Gmail address and no `hd` claim, or a lapsed company domain, may belong to someone else now). Link an existing account only after the user proved they own it: signed in to it, or entered a code mailed to its stored address. Creating a new account from a verified address is fine; signing in to an old one by address alone is not.
- `returnTo` accepts local paths only; anything else becomes `/`.
- A provider that does not answer within 8 s, or answers 5xx, gives 503; any rejected login gives 401.
- Microsoft `tenant`: `common` (default), `organizations` (work and school accounts only), `consumers` (personal accounts only) or a tenant GUID. A domain name is refused: tokens name their tenant by id.
