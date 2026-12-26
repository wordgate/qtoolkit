# CLAUDE.md

qtoolkit ("Quality Toolkit") is WordGate's Go toolkit: a monorepo of independent modules, one per service or
concern, each with its own `go.mod` and version. Services import only the modules they use. The modules are listed
in `go.work`; each documents itself in its package comment and, where there is one, its `README.md`.

Before you create or extend a module, use the `qtoolkit-module` skill: it has the code templates and the checklist.

## Rules

- **Go 1.26.0** in every `go.mod`.
- **Pushing to master publishes.** The release workflow tags every module with the next version. Never push to master
  without the owner's go-ahead.
- **No backward compatibility.** Delete old code and old configuration paths; no deprecated functions, no migration
  code, no second configuration format. Say what breaks in the commit message.
- **Less is more.** Every function, option and line must justify its existence:
  - no "potentially useful" helpers: callers combine the basic ones;
  - no option for what the service's own dashboard configures, or for what has a good default;
  - no interface for a possible future, no wrapper around logic used once. Three repeated lines are better than a
    premature abstraction.
- **Module directories** contain `go.mod`, `<module>.go`, `<module>_test.go`, `<module>_config.yml` if there is
  anything to configure, and `README.md`. Add the module to `go.work`.
- **Never commit credentials.** Templates use placeholders such as `YOUR_AWS_ACCESS_KEY`.

## Configuration

Viper is the only source. The service calls `viper.ReadInConfig()` once at startup; a module reads its own keys on
first use and needs no setup call.

- No environment variables inside a module (`os.Getenv`). A service that wants them calls `viper.AutomaticEnv()` itself.
- Load lazily, behind `sync.Once`. An error for a missing required key names its full path: `aws.s3.bucket is required`.
- The template `<module>_config.yml` in the module's directory describes every key.

Keys are `<module>.*`, except:

| Module | Keys, specific first |
|---|---|
| `aws/*` | `aws.<service>.*` → `aws.*` |
| `aws/sqs` | `aws.sqs.queues.<name>.*` → `aws.sqs.*` → `aws.*` |
| `db`, `growth`'s database | `database.*` |
| `asynq` | `asynq.*`; the connection from `redis.*` |
| `riverqueue` | `river.*`; the service passes the pool, usually from `pg` |
| `log`, `util` | also the top-level `is_dev` |
| `auth/oidc` | `auth.oidc.*`; the issuer and the session lifetime from `auth.*` |
| `exchange` | `exchange_rate.api_key`, nothing else |
| `openai/filesearch` | `openai.filesearch.*` → `ai.providers.openai.*` |

## Commands

Tests do not run on the developer's Mac (a hook blocks them). They run on k2ci through the `labtest` MCP server,
uncommitted changes included: `test_run(path=<worktree>, suites="...", args="...")`, then `test_wait(job)`.

| Suite | Runs |
|---|---|
| `go` | every module with `GOWORK=off`: vet and short tests |
| `workspace` | every module beside its siblings: build and vet, what the release workflow needs. Before a push to master |
| `kits`, `kits-10.6` | db, redis, asynq, mail, growth and the CRUD, tenant, auth, qt and example modules against redis and MariaDB 11.8 or 10.6 (the version we deploy). `args="crud -- -run TestPatch"` for a part. What touches SQL passes both. |
| `pg-integration` | `pg` and `riverqueue` against PostgreSQL |
| `growth` | `growth` against MySQL 8.4 |

On the Mac, `go build ./<module>/...` and `go vet ./<module>/...` work, in workspace mode.
After a change of dependencies run `go mod tidy` in the module. A module that needs an unpublished change of a
sibling works in workspace mode only: publish the sibling first, then raise the version in its `go.mod`. `example` is
the exception: it points at its siblings with `replace`, so it always builds against the code beside it.

## Design documents

Specs and plans are in `docs/superpowers/{specs,plans}/`. The TLA+ models are in `auth/spec/`,
`redis/spec/` (the broadcast), `asynq/spec/` (the cron), `growth/spec/` (Forget) and `exchange/spec/` (callers sharing a fetch): change the model with the code it describes. How to run
them: `auth/README.md` for the login kit, the `formal-verify` skill with `.matrix` and `.mutations` for the others.
