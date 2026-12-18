---
name: api
description: Use when a Go service built on qtoolkit needs REST endpoints for a model - a new resource, a new field or validation rule, a permission on an endpoint, tenant-scoped rows, or list/get/create/update/delete for an existing table.
---

# qtoolkit API resources

A resource is declared, not hand-written: the `crud` runtime serves list, get, create, patch and delete from a model and a few lines of declaration, and `crudtest` derives its tests.

## New resource

Call the `make_api` tool (MCP server `qt`), do not write the handlers yourself:

- `name`: `Course`; `fields`: `["title:string:required,max=200", "level:string:oneof=a|b,default=a"]`; `actions`: `["publish"]`.
- Types: `string text int int64 bool time json`. Rules: `required max=N min=N oneof=a|b default=x unique index filter create readonly`.
- An existing table: `table: "courses"` and `writable: ["title", "level"]` instead of `fields`. Name only what a client may set; every other column is read-only, and readable unless you give it `json:"-"`. The database comes from `database.dsn` in `config.yml`; never pass a DSN.
- `dryRun: true` shows the files first. It never overwrites a file; to change one, edit it.

The tool returns `rules` and `next`; follow `next`.

## Rules

<!-- rules:start -->
Where a change goes, in the files `make_api` wrote:

- `model.go` holds the fields. A client may write a field only if it carries `crud:"write"` (create and update) or `crud:"create"` (create only); validation rules are `binding` tags. Money is `int64` in the smallest unit.
- `hooks.go` (`beforeSave`) holds the rules a tag cannot say. Return an `*api.Error` (409 or 422) for what the client should read.
- `actions.go` holds extra verbs, `POST /:id/<name>`, registered with `Resource.Action`.
- `resource.go` holds `Filter`, `Search`, `Sort`, `Scope` (the rows a caller can reach, for every endpoint) and `Use` (permission checks, per operation).
- An endpoint that is not CRUD, such as a report over several tables, is a plain Gin handler: `api.Bind` for the body, `api.Answer(c, v, err)` at the end, `api.Fail` and `return` for an error before that.
- Where a front end calls the endpoints through the file `qt ts` writes, answer with a package-level type a page can name, not a local struct, and run `qt ts` again after a change of a body or an answer. `qt ts` does not read `crud` resources yet: it stops at the first one.
- A field that holds the id of another row (`CourseID`) needs the relation next to it: `Course *course.Course` with `json:"-" gorm:"-:migration"`. `crud` then refuses an id that is missing, deleted or of another tenant; without it any id is stored. Give the contract test that row: `crudtest.Rows(func() []any { return []any{&course.Course{ID: 1}} })`, with the id that `valid` uses.
- Do not nest resources in the URL: `/lessons` with `Filter("course_id")`, not `/courses/:id/lessons`. Related rows in lists, many-to-many and filters over two relations: see "Relations" in the README of `crud`.
- A column you add to `Filter` or `Sort` needs an index that starts with `[tenant_id,]` that column, or the contract test fails; `make_api` writes them for `filter` fields and `created_at`. If the table stays small for good, add `crudtest.NoIndex("column")` to `crudtest.Run` instead.
- With tenants, serve the resource from the handle of `tenant.Guard`, behind `tenant.Bind`; the shared handle refuses tenant models. On the guarded handle a condition is a plain comparison of columns with parameters: no function, arithmetic or literal in `Where` (a date range, not `DATE(created_at) = ?`), and `Having` only on `COUNT SUM MIN MAX AVG` of a column. A subquery stands only in `IN` or `EXISTS`, and never in a create, update or delete (read the values first). `Raw`, `Exec`, joins and `Save` of an unchanged or missing row are refused: use a model, `Preload` and `Updates`. `tenant.Bypass(ctx, reason)` only for a migration or a report over all tenants, with the reason written. A `unique` field is unique per tenant.
- Do not edit the generated `api_test.go` to make it pass: fix the rule or the declaration. Three edits are allowed: `crudtest.NoIndex` and `crudtest.Rows`, as above; and after `Use(...)` guards an operation, add `crudtest.With(...)` to `crudtest.Run` to sign in a caller who may do it, or the contract test fails for that operation. Add one test per business rule.
- After a change run `go test ./internal/<name>/`; `QTOOLKIT_TEST_DSN` must point at a MariaDB where the user may create databases.
<!-- rules:end -->
