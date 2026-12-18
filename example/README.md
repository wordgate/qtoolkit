# example

A small service on the kits: login with a password or an e-mail code and a new password by code with [`auth`](../auth), one resource with [`crud`](../crud), one tenant per row with [`tenant`](../tenant), one permission. Copy from it.

```bash
cp example_config.yml config.yml           # fill in the database, redis, the mail server and a key
go run . add ann@example.com 1 admin       # tenant 1; prints the password of a new user
go run .

curl localhost:8080/auth/login -d '{"email":"ann@example.com","password":"..."}'
curl localhost:8080/auth/password/code -d '{"email":"ann@example.com"}'    # mails a code
curl localhost:8080/auth/password -d '{"email":"ann@example.com","code":"...","password":"..."}'
curl localhost:8080/tenants/1/courses -H "Authorization: Bearer $ACCESS_TOKEN"
```

| File | Holds |
|---|---|
| `main.go` | the order that matters: migrate on the shared handle, then `tenant.Guard`, then the routes |
| `login.go` | all of signing in and setting a new password, to copy: the routes, find the account, store the hash, mail the code |
| `internal/access` | users, members and their roles; `Tenant` is the resolver for `tenant.Bind` |
| `internal/course` | the resource: `qt make api Course title:string:required,max=200 credits:int:min=0 --tenant`, then the `Use` line in `resource.go` and the admin in `api_test.go` |

- The tenant is in the path, and the resolver reads the membership on every request: a removed member is out at once. It asks on the guarded handle, inside the requested tenant.
- The role comes with the membership. `Use(crud.Delete, access.Require("admin"))` checks it on one operation.
- Sessions and users have no tenant and stay on the shared handle.
- `SetTrustedProxies(nil)` is for a service without a proxy in front. Behind a load balancer, list its addresses, or all users share one login limit.
