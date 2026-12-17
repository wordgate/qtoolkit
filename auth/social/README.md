# auth/social

Google, Microsoft and GitHub login for Gin. Configuration: `social_config.yml`.

```go
err := social.Mount(r, func(c *gin.Context, id social.Identity, returnTo string) {
    // find or create the user by (id.Provider, id.Subject), then log in and redirect to returnTo
})
```

Routes: `GET /auth/social/:provider` (optional `?return_to=/path`) and `/auth/social/:provider/callback`.

- State, nonce and a PKCE S256 verifier live in a 10-minute `HttpOnly`, `SameSite=Lax` cookie, cleared on the callback.
- `Identity.Email` is only trusted when `EmailVerified`. Microsoft is never verified. GitHub reports its primary, verified address, else none.
- Use `(Provider, Subject)` as the key, not the e-mail.
- `return_to` accepts local paths only; anything else becomes `/`.
- A provider that does not answer within 8 s gives 503; any rejected login gives 401.
