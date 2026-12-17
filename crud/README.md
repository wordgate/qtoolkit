# crud

Tested CRUD endpoints for a GORM model on MySQL or MariaDB, from a short declaration.

```go
var Resource = crud.New[Announcement]().
	Filter("brand").
	Sort("-created_at").
	BeforeSave(checkVersions).
	Action("activate", activate)

api := router.Group("/api", signIn) // without it the endpoints are open to everybody
Resource.Mount(api, "/announcements", db)
```

| Endpoint | Does |
|---|---|
| `GET path` | one page; `?page`, `?pageSize`, declared filters, `?q=`, `?sort=` |
| `POST path` | create |
| `GET path/:id` | read |
| `PATCH path/:id` | change the fields in the body, and no others |
| `DELETE path/:id` | delete, softly if the model has `gorm.DeletedAt` |
| `POST path/:id/<action>` | run an action on the locked row |

Answers use the envelope of [`api`](../api). Declarations name database columns; clients see JSON names.

## The model

```go
Title  string `json:"title" gorm:"size:200;not null" crud:"write" binding:"required,max=200"`
Owner  string `json:"owner" gorm:"size:20;not null" crud:"create"`
Views  int    `json:"views"`
```

- `crud:"write"`: the client may set it on create and update. `crud:"create"`: on create only. Anything else in a body is a 422 that names the key.
- `binding` holds the validation rules. An update validates the whole merged row.
- An empty value of a column with a default becomes the default, on create and on update. `0` and `false` count as empty, so a non-string column with another default must be a pointer; `Mount` panics otherwise.
- `null` in the body means empty: `NULL` for a pointer, the zero value for anything else.

## The declaration

- `Only(crud.List, crud.Get)` limits the endpoints.
- `Scope` limits the rows all endpoints can reach; a row outside is a 404. It does not judge the values being written: check those in `BeforeSave`. Call GORM scope functions directly, `f(q)`; with `q.Scopes(f)` every request fails.
- `Use(crud.Create, mw)` and `Use("activate", mw)` run middleware before one endpoint. Permission checks go here.
- `BeforeSave(ctx, tx, old, row)` runs in the transaction after the validation rules passed; `old` is nil on create. `Action(ctx, tx, row)` gets the locked row. Both may change `row`, and an error rolls back. Return an `*api.Error` for what the client should read; any other error is a plain 500.
- Associations are never written.
- A duplicate key or a foreign key violation is a 409. A value the column cannot hold is a 422 if the client may write the column.

An endpoint that does not fit is an ordinary Gin handler: leave it out with `Only` and register it next to the resource.

## Tests

```go
func TestContract(t *testing.T) { crudtest.Run(t, Resource, Valid) }
```

`crudtest.Run` derives tests from the declaration. `Valid` returns a row that passes every rule, with different values for unique columns on each call. `crudtest.With(mw)` signs in a user for `Use` or `Scope`. With `go test -v`, lines with `not covered` name what it could not derive. Test business rules and actions yourself.

Each column that a list sorts or filters by needs an index that starts with it, or with `tenant_id` and it if the table has a `tenant_id`; without `Sort` that is the primary key. `Run` reads the indexes of the real table and fails with the tag to add. For a table that stays small, say so in the test: `crudtest.NoIndex("brand")`. `Search` is not checked: no index helps `LIKE '%x%'`, so it reads every row that the filters leave. Columns that only a `Scope` uses are not checked either.

`crudtest.DB(t, &Model{})` returns a transaction that is rolled back when the test ends. It needs `QTOOLKIT_TEST_DSN`, a server on which it may create and drop databases named `<database>_<hash>`. Without it, tests are skipped, or fail when `CI=true`.

## Example

[`example/announcement`](example/announcement) is the announcement admin API of k2app (`api/api_admin_announcements.go` at `f4d132704`) on this module. Run it with `go run ./example -dsn '...'`.

| Code lines | k2app | here |
|---|---|---|
| endpoints, rules and model | 298 (281 + 17) | 68 |
| shared runtime | | 555 |

Counted with `grep -vE '^\s*(//.*)?$' | wc -l`: without blank and comment lines, for the example `{model,resource,hooks,actions}.go`.

It differs from k2app on purpose:

- `PATCH` instead of `PUT`; a missing field stays as it is.
- An error has a real HTTP status, not 200.
- Times are RFC 3339, not Unix seconds.
- An unknown brand in the filter is a 422, not "all brands". Brands are lower case only.
- `isActive` in a body is a 422: use the actions.
- `message` is limited to 500 characters, not bytes.
- There is a `GET path/:id`.

It stores `linkUrl` as given. A service that opens links from less trusted authors should check the scheme and host in `BeforeSave`.

No configuration.
