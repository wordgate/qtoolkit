# qt

Generates a `crud` resource: model, resource, hooks, actions, factory and contract test.
It writes each file once and never overwrites one. `qt ts` writes the TypeScript calls of a service.

```bash
qt make api Course title:string:required,max=200 credits:int level:string:oneof=a|b,default=a \
  --action publish [--dir internal] [--dry-run]
```

Run it in the repository root. Files go to `<dir>/<name>/` (`dir` defaults to `internal`);
a path that leaves the repository, by `..`, an absolute path or a symlink, is an error and
nothing is written. A file that exists is reported as `exists` and left alone.

## Fields

`name:type[:rule,...]`. Types: `string text int int64 bool time json`.
Rules: `required max=N min=N oneof=a|b default=x unique index filter create readonly`.

- A field is writable by clients (`crud:"write"`); `create` makes it writable on create only,
  `readonly` not at all. Rules become `binding` tags.
- `required` on anything but a string, a non-zero `default` on `int`, `int64` or `bool`, and every
  `time` field make the Go type a pointer, so that `0`, `false` and "absent" differ.
- The list sorts by `created_at`, so the model carries an index `([tenant_id,] created_at)`, and a `filter` field one `([tenant_id,] field, created_at)` instead of a plain index on the field; `--from-table` changes no index and lists the missing one at the top of `model.go`.
- `default` and `oneof` values may hold only letters, digits and `_ . -`.
- Money is `int64` in the smallest unit.

A table with a `deleted_at` column soft-deletes: a deleted row keeps its `unique` values, so
creating the same value again is a 409.

## From a table

```bash
qt make api Course --from-table courses --writable title,level [--config config.yml]
```

Reads the columns of `courses` from the database in `database.dsn` of the viper config file
(`config.yml` by default; no environment variable). The DSN is never printed. Nullable columns
become pointers, `enum` becomes `oneof`, column comments become field comments. The table needs
exactly one primary key and only these column types: `varchar char text enum tinyint(1) tinyint
smallint mediumint int bigint datetime timestamp date`; anything else is an error naming the
column. A default that is not letters, digits and `_ . -` is an error too. A column over 768
characters keeps its length but loses its `unique` or `index` rule (MariaDB cannot index it).

Each column keeps its exact database type in a `type:` tag (for example `type:enum('a','b')`,
`type:mediumtext`, `type:datetime`), so `AutoMigrate` on the existing table changes nothing; a type
that is not on the list of known formats is an error. Comments, `DEFAULT ''` and indexes are written
too, indexes under their own names (`index:by_grp`, `uniqueIndex:uniq_slug,priority:1`). What a
tag cannot hold (a comment with `;` or a quote, an expression default such as `uuid()`) makes
GORM alter that column, so the model starts with a `DO NOT run AutoMigrate on this table` comment
that lists those columns. Indexes the model cannot write (prefix, descending, odd names) are left
out; AutoMigrate does not touch them.

`--writable` names the columns a client may write (`crud:"write"`); every other column is read-only,
so `is_admin` or `balance` cannot become writable by accident. A `NOT NULL` column without a default
that is not named says so in a comment: set it in `beforeSave`. Every column can be read, except one
whose name looks like a secret (`password`, `token`, `hash`, `api_key`, ...), which is hidden and
read-only: read the generated `model.go` and give `json:"-"` to what a client must not see. A table with a `tenant_id` column
(NOT NULL, integer or string) is a tenant resource, with or without `--tenant`: the column becomes
`TenantID`, never readable or writable by a client, and the generated test runs
`crudtest.Tenants`. A unique index of that table that does not start with `tenant_id` is left as it
is and listed in a warning at the top of `model.go`: a tenant can learn that another holds the value.

`--tenant` adds a `TenantID` field that no client can write; a `unique` field becomes a unique index that starts with `tenant_id`; the generated test runs the contract with two tenants (`crudtest.Tenants`). Mount the resource on the handle of `tenant.Guard`, behind `tenant.Bind`.

## TypeScript

```bash
qt ts [packages] > web/packages/api/src/gen.ts   # default ./... ; run in the module root
```

Reads the gin routes of the packages, which must include the code that builds the router, and writes
one TypeScript file: the types, and `server`, one call per route named after its handler. Commit the
file; the front end's check runs the command again and fails on a difference
(`git diff --exit-code`).

- A route is `GET POST PUT PATCH DELETE` on a gin router, with the group prefixes joined as gin joins
  them (`Group("v1")` is `/v1`), whose handler is a function of the loaded packages. A handler made by a
  call (a kit's, such as the login) is left out: write that call by hand.
- In the handler and the functions it hands its `*gin.Context` to: `api.Bind` is the body, `api.OK`,
  `api.Answer` and `api.List` the answer, `api.PageFrom` a `PageQuery` argument.
- Types follow `encoding/json`: of several embedded fields with one name the outer one counts, a number
  with the option `string` is a `string`, `[4]byte` is `number[]` and `[]byte` a `string`. A name that is
  no identifier is quoted (`'user-id'`). A body field is optional unless `binding:"required"`; an
  answer field is optional with `omitempty`, `| null` as a pointer. Package-level structs and string
  types are declared under their Go name (a string type with constants is their union); local structs
  are inline, so give a name to what a page names. Interfaces and types with their own `MarshalJSON`
  are `unknown`. A nil slice is sent as `null` but typed as an array: answer with an empty one.
- The file imports `request<T>(method, path, body?)` from `./client`, which sends the JSON and returns
  the `data` of the answer.

It writes nothing, and names the place, when a route cannot be read: a handler that answers with none
of `api.OK`, `api.Answer`, `api.List` or with two types, a GET that binds a body, a function literal as
handler, a path or a `gin.H` key that is not a constant, a router variable, parameter or field that
gets a second router (assigned twice, or a mount function called with two groups), two routes with one
handler, two Go types with one name, a Go type `Page` or `PageQuery` (the file declares its own), a
body or local type that holds itself, or a `crud` resource (not supported yet).

## MCP

`qt mcp [--config config.yml]` serves one tool, `make_api`, over stdio, with the same options as
the command (`name fields table writable tenant actions dir dryRun`). The repository root is the working
directory. There is no DSN argument: for `table` the server reads `database.dsn` from `--config`.
It returns `{files: [{path, status}]}`, with `content` too for a dry run.
