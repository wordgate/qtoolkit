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
- A duplicate key, a foreign key violation or a row that someone else has just changed (see [Concurrent writes](#concurrent-writes)) is a 409. A value the column cannot hold is a 422 if the client may write the column.

- A path with an `:id` above the resource, such as `/courses/:id/lessons`, panics in `Mount`: `:id` is the row. `crud` takes nothing else from the path either. Mount `/lessons` with `Filter("course_id")` and ask for `/lessons?courseId=7`.

An endpoint that does not fit is an ordinary Gin handler: leave it out with `Only` and register it next to the resource.

## Relations

A row that belongs to another declares it in the model, as usual in GORM:

```go
CourseID uint64  `json:"courseId" gorm:"not null" crud:"write" binding:"required"`
Course   *Course `json:"course,omitempty" gorm:"-:migration"`
```

A create, and an update that changes `courseId`, then looks the course up before `BeforeSave`. One that is missing, softly deleted or of another tenant (on the handle of `tenant.Guard`) is a 422 `courseId: not found`. Only columns the client may write are checked. `-:migration` keeps `AutoMigrate` from adding a foreign key; leave it out to get one.

The course is not locked. If another request deletes it between the look-up and the insert, the lesson is stored without a course. A foreign key prevents that for rows that are really deleted: the create is then a 409. Where `innodb_snapshot_isolation` is on (MariaDB 11.8, not 10.6), it is one also for a softly deleted course. Deleting a course leaves its lessons, unless a foreign key refuses it with a 409.

**Show the related row** with one more statement for the whole page. The answers to create and update do not have it.

```go
Scope(func(c *gin.Context, q *gorm.DB) *gorm.DB { return q.Preload("Course") })
```

To show fewer fields, point to a smaller type with the same `TableName`. Keep three things: `-:migration`, or `AutoMigrate` changes the table to the small type; `TenantID`, or the guard refuses the read; `DeletedAt`, or deleted courses are shown and accepted.

**Many-to-many** is a resource for the link table:

```go
type Enrollment struct {
	ID       uint64  `json:"id" gorm:"primaryKey"`
	TenantID int64   `json:"-" gorm:"not null;index;uniqueIndex:idx_enrollment,priority:1;index:idx_enrollments_member_id,priority:1"`
	CourseID uint64  `json:"courseId" gorm:"not null;uniqueIndex:idx_enrollment,priority:2" crud:"create" binding:"required"`
	Course   *Course `json:"course,omitempty" gorm:"-:migration"`
	MemberID uint64  `json:"memberId" gorm:"not null;uniqueIndex:idx_enrollment,priority:3;index:idx_enrollments_member_id,priority:2" crud:"create" binding:"required"`
}

crud.New[Enrollment]().Only(crud.List, crud.Create, crud.Delete).Filter("course_id", "member_id")
```

Joining twice is a 409. Give it no `DeletedAt`: a deleted link would keep its unique key, and joining again would be a 409. If the links have rules of their own ("a course keeps one owner"), write the endpoints by hand.

**Filter over two relations**, here the lessons of a teacher, with a subquery on the same `db` that `Mount` gets:

```go
Scope(func(c *gin.Context, q *gorm.DB) *gorm.DB {
	if s, ok := c.GetQuery("teacherId"); ok {
		id, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			_ = q.AddError(api.Invalid("teacherId", "must be a number"))
			return q
		}
		courses := db.WithContext(c.Request.Context()).Model(&Course{}).Select("id").Where("teacher_id = ?", id)
		q = q.Where("course_id IN (?)", courses)
	}
	return q
})
```

Parse the value: MariaDB reads the text `abc` as 0. Both columns need an index, and `crudtest` does not check them.

## Concurrent writes

Update, delete and actions first lock the row, so two requests for one row wait for each other, and both succeed. If a `Scope` or a hook reads something and the transaction then locks or writes a row that has changed since, MariaDB 11.8 refuses with error 1020. That is a 409, nothing is stored, and the client reads the row again and retries; `crud` does not. MariaDB 10.6 goes on with the new row.

If a rule covers several rows ("a course keeps one owner"), take one lock for all of them: lock the parent row, as the first statement of the transaction, in every endpoint that writes them. A service that locked the rows one by one got error 1020 and then deadlocks (1213) on MariaDB 11.8. An action of the parent starts with that lock. `BeforeSave` of a child is too late for it: leave those endpoints out with `Only` and write them by hand.

## Tests

```go
func TestContract(t *testing.T) { crudtest.Run(t, Resource, Valid) }
```

`crudtest.Run` derives tests from the declaration. `Valid` returns a row that passes every rule, with different values for unique columns on each call. `crudtest.With(mw)` signs in a user for `Use` or `Scope`. With `go test -v`, lines with `not covered` name what it could not derive. Test business rules and actions yourself.

A model that belongs to another needs the row that `Valid` points to; `Run` then also tests that a missing one, and with `Tenants` one of the other tenant, is refused:

```go
crudtest.Rows(func() []any { return []any{&Course{ID: 1, Title: "Go"}} })
```

Each column that a list sorts or filters by needs an index that starts with it, or with `tenant_id` and it if the table has a `tenant_id`; without `Sort` that is the primary key. `Run` reads the indexes of the real table and fails with the tag to add. For a table that stays small, say so in the test: `crudtest.NoIndex("brand")`. `Search` is not checked: no index helps `LIKE '%x%'`, so it reads every row that the filters leave. Columns that only a `Scope` uses are not checked either.

`crudtest.DB(t, &Model{})` returns a transaction that is rolled back when the test ends. It needs `QTOOLKIT_TEST_DSN`, a server on which it may create and drop databases named `<database>_<hash>`. Without it, tests are skipped, or fail when `CI=true`.

`crudtest.DSN(t)` is the address of a second database, for a service that opens its own connections and for requests that race for a row. Nothing is rolled back there, so each test makes its own rows. `DB` and `Run` do not see them, so a package may use both for the same tables.

## Example

[`example/announcement`](example/announcement) is the announcement admin API of an existing service, written again on this module. Run it with `go run ./example -dsn '...'`.

| Code lines | by hand | here |
|---|---|---|
| endpoints, rules and model | 298 (281 + 17) | 68 |
| shared runtime | | 593 |

Counted with `grep -vE '^\s*(//.*)?$' | wc -l`: without blank and comment lines, for the example `{model,resource,hooks,actions}.go`.

It differs from the original on purpose:

- `PATCH` instead of `PUT`; a missing field stays as it is.
- An error has a real HTTP status, not 200.
- Times are RFC 3339, not Unix seconds.
- An unknown brand in the filter is a 422, not "all brands". Brands are lower case only.
- `isActive` in a body is a 422: use the actions.
- `message` is limited to 500 characters, not bytes.
- There is a `GET path/:id`.

It stores `linkUrl` as given. A service that opens links from less trusted authors should check the scheme and host in `BeforeSave`.

No configuration.
