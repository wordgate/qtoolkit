# qtoolkit

WordGate's Go toolkit: independent modules, one per service or concern, each with its own `go.mod` and version. Import only
the ones you use.

## CRUD, tenant and login kits

- [`api`](api), [`crud`](crud) and [`qt`](qt): CRUD endpoints from a model and a short declaration, with generated files and tests.
- [`tenant`](tenant): one tenant per row, enforced under GORM for every request.
- [`auth`](auth): passwords, e-mail codes, sessions, social login and Gin middleware.
- [`auth/oidc`](auth/oidc): makes such a service an OpenID provider, "sign in with our account" for other programs.

[`example`](example) is a small service on all of them: copy from it.

The Claude Code plugin gives Claude the generator as a tool (`make_api`) and two skills: where a change to a resource goes, and how to wire up sign-in:

```bash
claude plugin install qtoolkit --marketplace wordgate/qtoolkit
```

It starts `go run github.com/wordgate/qtoolkit/qt@<version> mcp`, so Go must be installed.

## Database, Redis and background tasks

- [`db`](db): the MariaDB/MySQL handle, `db.Get()`. It reconnects by itself.
- [`redis`](redis): the client, a JSON cache, and a broadcast to WebSockets that closes a subscriber rather than lose a message.
- [`asynq`](asynq): background tasks and crons. A tick makes one task however many replicas run, and a deploy waits for running tasks.

## Configuration

Viper is the only source: the service calls `viper.ReadInConfig()` once, and each module reads its own keys on first use.
The template `<module>_config.yml` in a module's directory describes every key; copy the part you need and replace the
`YOUR_...` placeholders. Never commit real credentials.
