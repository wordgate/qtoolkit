# CRUD kit design (board #2)

Status: direction approved by the owner on 2026-12-17; this document fixes the details.

## Problem

Most endpoints in our services repeat the same code and differ by a few rules.
Evidence: the admin announcement API in k2app (`api/api_admin_announcements.go` at
`f4d132704`) has 6 endpoints. They take 281 code lines plus a 17-line model (blank and
comment lines excluded). The real rules are a version format, two enums and "an expired
announcement cannot be activated". A prototype of this design expresses them in 43 lines,
model included, on top of a shared runtime of about 290 lines.

## Decisions

1. Gin + GORM + MariaDB. No OpenAPI generation, no project generator.
2. Repeated behaviour lives in a **runtime library**, not in generated code. A fix in the
   library reaches every endpoint.
3. The generator writes thin files once and never overwrites a file. After that, adding a
   field is one line in `model.go`.
4. MCP is the main entrance, shipped with a skill in one Claude Code plugin. The CLI calls the
   same Go function.

## Modules

| Module | Responsibility | Depends on |
|---|---|---|
| `api` | response envelope, error type, validation, pagination | gin, validator |
| `crud` | resource runtime; package `crud/crudtest` holds the test kit | `api`, gorm, gin |
| `tenant` | optional one-tenant-per-row guard | `api`, gorm, gin |
| `qt` | `qt make api` and `qt mcp` | `crud` (templates only), cobra, MCP go-sdk |

None of them imports `auth`. `auth` imports `api` only.

## File layout in a service

    internal/announcement/
      model.go      fields, validation tags, which fields a client may write
      resource.go   endpoints, filters, sort, hooks and actions wired together
      hooks.go      business differences (BeforeSave)
      actions.go    extra verbs; generated only when actions are requested
      factory.go    one valid row for tests
      api_test.go   contract tests, plus TODO cases for business rules

An endpoint that differs too much is an ordinary Gin handler: leave it out with `Only`
and register it next to the resource.

## Resource semantics

- Endpoints: `GET path`, `POST path`, `GET path/:id`, `PATCH path/:id`, `DELETE path/:id`,
  `POST path/:id/<action>`.
- **Writable fields are opt-in**: `crud:"write"` (create and update) or `crud:"create"`
  (create only). Any other key in the body is a 422 naming the key. This blocks mass assignment.
- PATCH changes only the keys that are present, zero values included. The row is locked
  (`SELECT ... FOR UPDATE`), the merged row is validated in full, and only changed columns
  are written.
- An empty string for a column with a non-empty string default stores the default, on create
  and on update (the prototype stored `""` on update). A non-string column whose default is not
  the zero value must be a pointer, otherwise `Mount` panics: GORM cannot tell "0" from "unset".
- Filters accept only declared columns. A value that does not parse strictly is a 422 (GORM's
  own conversion turned `isActive=zzz` into `false`).
- Lists: `page` from 1, `pageSize` default 10, max 100, primary key as tie-breaker.
- Associations are never written by the runtime.
- `BeforeSave` and actions run inside the transaction and receive it.

## Envelope

Success `{"code":0,"data":...}`. Failure `{"code":422,"message":"...","fields":{"minVersion":"..."}}`.
A code is either an HTTP status or a status followed by three digits (`403007`), as in k2app.
The HTTP status is the first three digits. k2app answers 200 for errors; new services use the
real status so that proxies, monitoring and clients see failures. Field keys are JSON names.

## Tenant guard

Scope: one row belongs to one tenant. Membership, roles and switching stay in the service.
Rows limited by organisation *and* person (Arbella) are out of scope.

- `tenant.Guard(g)` opens a **second GORM handle on the same pool** and puts a *fence* on the
  shared one. The shared handle keeps working for migrations, growth and the auth store, but
  refuses any model that has a `TenantID` field. Using the wrong handle is an error, not a leak.
- `tenant.Bind(resolve)` is Gin middleware; `resolve` is written by the service and returns
  the tenant or an error (403 by default).
- Models with a `TenantID` field are scoped; others pass through.

Measured on MariaDB 10.6 and 11.4 with GORM 1.31.2, the rows about conditions, subqueries and the
id that fits on 10.6 and 11.8:

| Case | Result |
|---|---|
| list, count, pluck, subquery, batches, `Or`, nested transaction | own rows only |
| read, update, delete another tenant's row by id | not found / 0 rows |
| forged tenant on create; changing `tenant_id` on update | own tenant kept |
| `Save` or upsert with another tenant's id | refused (GORM turns `Save` into an upsert: this overwrote a foreign row without the check) |
| no tenant, zero tenant, tenant of the wrong type (`"1abc"`) | error, nothing returned |
| raw SQL, `Table()` without a model, string joins, create from a map | refused unless `tenant.Bypass` |
| function, arithmetic or literal in a condition (`Where`, `Having`), which the server may run on foreign rows | refused |
| subquery of another tenant; any subquery in a create, update or delete | refused |
| tenant id that the real column would cut, clamp or convert | `ErrNoTenant` |
| raw fragment that reads another table, in `Where`, `Select`, `Order`, `Having`, `Preload`, `gorm.Expr`, or a subquery from the shared handle | refused |
| fragment that closes the tenant condition's parenthesis (`1=1) OR (1=1`), hides one in a string literal (`title = '(' OR 1=1) OR (title = ')'`) or cuts it with a comment | refused |
| tenant model on the shared handle: find, count, row, update, create | refused |
| `AutoMigrate` on the shared handle, models without a tenant on either handle | work |

How fragments are caught: the guard checks the text of each clause before it is sent. It marks
both ends of every subquery it builds with comments that are random per process and differ per
tenant, and refuses a `SELECT` without the marks of the same tenant, any other comment, any quote
character and any non-ASCII byte: GORM's own statements use placeholders, so these can only come
from a raw fragment. Without literals, counting parentheses per fragment is sound.

That is not enough for conditions. The server may test the caller's condition before the one on
`tenant_id` (index condition pushdown, constant tables, `HAVING` moved to `WHERE`), so a function
in it runs on foreign rows and can copy, fail or sleep. A condition is therefore parsed and has to
consist of plain comparisons between columns of the model and parameters; everything else is
refused. Rewriting it to `CASE WHEN tenant_id = ? THEN ... END` does not help: the optimizer folds
the `CASE` away. In writes, which run in strict mode, a comparison that converts a value can fail
and quote it, so writes take no subqueries and compare a column only with values of its type.

Costs and limits:

- Refused although harmless: `Save` of an unchanged own row, `Association().Append`, nested
  association create, any string literal in a fragment (`title <> ''`). Use `Updates`, create
  children explicitly, pass values as parameters (`title <> ?`).
- Functions in conditions (`DATE(created_at) = ?`) are refused: use a range, or a stored column.
- The rules about conditions were tested with attacks on small tables on MariaDB 10.6 and 11.8.
  This is not a proof for every plan. The time a comparison takes can still depend on foreign rows.
- **Not stopped**: raw SQL on the shared handle (`g.Raw`, `g.Exec`). `tenant.Lint`, run by the
  generated tests, reports it. The guard prevents mistakes; it is not a sandbox against a
  developer who wants around it.

## Misuse: which layer stops it

| Layer | Stops | Can be forgotten? |
|---|---|---|
| runtime: guard and fence | everything in the table above | no |
| generated tests: `crudtest.Tenants` (calls `tenant.Lint`) | raw SQL on the shared handle, a wrong `Scope` | only if the test is deleted |
| plugin skill | choosing the wrong approach in the first place | yes |

A skill is advice to a model and is sometimes not followed, so no guarantee rests on it.

## Claude Code plugin

One plugin, `qtoolkit`, in this repository (`.claude-plugin/marketplace.json`, `plugin/`):

- **MCP server** `qt mcp`, tool `make_api`: does the work. Its result carries the next steps and
  the rules for the files it wrote, so they arrive even if the skill did not load.
- **Skill** `api`: when to use the tool, where business rules go, what not to do.

It starts with `go run github.com/wordgate/qtoolkit/qt@<version> mcp`, so there is nothing to
install. Measured on a minimal server: 10 s for the first build with an empty cache, 0.3 s after
that. The real server is larger, so its first start is checked against Claude Code's MCP startup
timeout before release. The CLI command `qt make api` stays because tests and other editors need an entry point;
it is the same function.

## Out of scope

Project scaffolding, OpenAPI, migrations (services keep AutoMigrate or goose), Arbella's
existing sqlc code, changing k2app itself.
