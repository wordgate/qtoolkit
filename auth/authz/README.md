# auth/authz

A Casbin guard for Gin routes. The service owns the model, the policy and its storage; the guard asks the enforcer.

```go
e, _ := casbin.NewEnforcer("model.conf", adapter)
r.GET("/schools/:school/classes",
    verifier.Required(),
    authz.Require(e, func(c *gin.Context) string { return c.Param("school") }, "classes", "read"),
    list)
```

- The request is `(user id, object, action)`, or `(user id, domain, object, action)` when `domain` is not nil. The
  user id is `auth.Principal.UserID`. The model's `request_definition` must match: `r = sub, obj, act` or
  `r = sub, dom, obj, act`.
- No principal: 401. Refused: 403. Enforcer error: 500, and the request is refused. The error is left in `c.Errors`
  for the logger; the client sees only `server error`.
- `Require` takes a `casbin.IEnforcer`, so a `SyncedEnforcer` works.
- It does not load or reload policy and does not know tenants: derive the domain from the request in the `domain`
  function.
