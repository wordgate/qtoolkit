# Relations in `crud`, and endpoints outside it

Status: approved by the owner on 2026-12-17 and built; the last section says what differs. "Today" below is the state before.
Replaces the proposal for `api.Handle`.

## Goal

Less code to write for each endpoint, while the endpoints stay correct and efficient. A thing is built only if existing
code shows the need and today's kits cannot do it in a few lines.

The evidence comes from two existing services, read but not changed: a pilot on the kits (21 hand-written endpoints), and
one without them. Prototypes ran on MariaDB 10.6 and 11.8, and were thrown away.

## Decisions

| Question | Decision | Library code, without tests |
|---|---|---|
| A row that belongs to another: does the parent exist, in the same tenant? | **Build**: checked by `crud` when the model declares the relation | 22 lines, and about 66 in `crudtest` |
| `:id` in the path above a resource | **Build**: `Mount` panics | 8 lines |
| The end of each hand-written endpoint | **Build**: `api.Answer(c, v, err)` | 7 lines |
| Typed endpoints, `api.Handle` | Do not build | 84 lines saved |
| Lists with the related row | Works today: `Preload` in `Scope`. Document | 0 |
| Many-to-many | Works today: a resource for the link table. Document | 0 |
| Filter over two relations | Works today: a subquery in `Scope`. Document | 0 |
| Filter over three or more | Write the endpoint by hand | 0 |
| No delete while there are children | Do not build | 0 |
| Actions with input | Do not build until an endpoint needs it | 0 |

The examples use courses, lessons that belong to a course, and members who join courses.

## Build: the parent must exist

Today a client can create a lesson in any course. Measured on a guarded handle, `POST /lessons` with the id of

| course | today | with a foreign key in the database (inferred) | proposed |
|---|---|---|---|
| its own | 200 | 200 | 200 |
| none | **200** | 409 | 422 `courseId: not found` |
| one that is softly deleted | **200** | **200** | 422 |
| another tenant's | **200** | **200** | 422 |

`tenant.Guard` does not help: it limits the rows that a statement reaches, not the values in them. Such
checks are easy to forget, and nothing fails when one is.

By hand it is 13 lines for each relation, plus its tests. It also breaks the contract test: `crudtest.Run` starts each
test with empty tables and has no way to store a course first, so it fails with `courseId: not found` (measured).

```go
BeforeSave(func(ctx context.Context, tx *gorm.DB, old, row *Lesson) error {
	if old != nil && old.CourseID == row.CourseID {
		return nil
	}
	var n int64
	if err := tx.Model(&Course{}).Where("id = ?", row.CourseID).Count(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return api.Invalid("courseId", "not found")
	}
	return nil
})
```

Proposed is one line in the model, an ordinary GORM relation, and no new function:

```go
CourseID uint64  `json:"courseId" gorm:"not null;index" crud:"write" binding:"required"`
Course   *Course `json:"-" gorm:"-:migration"`
```

- On create, and on an update that changes the column, `crud` looks the parent up on the same handle, in the same
  transaction, before `BeforeSave`. The tenant and soft deletion apply because it is a normal read of the model.
- Only columns that the client may write are checked. An empty value is left to `binding:"required"`.
- Cost, measured: one more statement, by primary key, on create or when the parent changes; none on other updates.
- `-:migration` keeps `AutoMigrate` from adding a foreign key. Leave it out to get one.
- No lock on the parent. A course can be deleted softly while it has lessons, so a lock would prevent nothing.
- Not covered: rules between two parents ("both belong to the same customer"). They stay in `BeforeSave`.

`crudtest.Run` derives the tests: a parent that is missing, and with `Tenants` one of the other tenant, on create and on
update. It needs the rows that `Valid` points to. That is one new option, and what a check by hand lacks today:

```go
crudtest.Rows(func() []any { return []any{&Course{ID: 1, Title: "Go"}} })
```

The prototype caught both planted bugs: the check removed, and the check done without the tenant. Where the table has a
real foreign key the update half cannot be set up, and is logged as `not covered`. So is a writable `..._id` column
without a declared relation.

This changes resources that already declare a relation on a writable column: an id that was accepted is now a 422, and
their contract test needs `Rows`.

## Build: a wrong nested path fails at startup

`crud` reads the row from `:id`. Mounted under a path that has an `:id` already, it reads the wrong one. Measured with
Gin: `GET /courses/7/lessons/3` gives `c.Param("id") == "7"`, so `crud` would read, change or delete lesson 7, without an
error.

`Mount` puts the router's base path and its own path together and panics if `:id` is in them:

```
crud: Lesson: /courses/:id/lessons: :id is the row, name the parameter above it after its resource
```

It works for both ways to get there, a group and the path itself. Other parameters, such as `/spaces/:space/lessons`, are
normal and stay allowed. On one router `/courses/:id` and `/courses/:course/lessons` cannot be together: Gin panics.

Rather than nest, mount `/lessons` with `Filter("course_id")` and ask for `/lessons?courseId=7`. `crud` takes nothing
else from the path: a `:course` in it neither limits the list nor sets `courseId`, unless a `Scope` and a hook do it.
The README says so.

## Build: `api.Answer`

```go
// Answer answers with v, or with err if there is one.
func Answer(c *gin.Context, v any, err error)
```

Five lines at the end of an endpoint become one.

## Do not build: `api.Handle`

The proposal was `func(ctx, in In) (Out, error)` as an endpoint, with the input filled from path, query and body. All
endpoints of the pilot that fit were converted. The pilot's tests passed, except an import rule that the location of the
prototype broke.

| The pilot's two packages | Code lines | Saved |
|---|---|---|
| today | 1049 | |
| with `api.Answer` | 1013 | 36 (3 %) |
| with `api.Handle` | 955 | 94 (9 %) |

Counted with `grep -vE '^\s*(//.*)?$' | wc -l`, without the library. Part of the 94 is a header and a
check that moved into middleware, which needs no `Handle`.

Why 9 % is not enough:

- **It does not fit everywhere.** 16 of 21 endpoints converted. Paged lists, those that need the client's address, and
  the kit's own login stay as they are, so a reader has to know two styles.
- **It prevents no mistake that we make.** The argument was a forgotten `return` after an error. Over a thousand error
  answers in existing code were checked by a script, and not one lacks its `return`.
- **Tests do not get shorter.** Permissions and the tenant come from middleware, so the pilot's tests go through HTTP,
  and have to. A test that calls the function skips what matters most.
- **It adds things to learn**: two tags, a named type for each shared input, `struct{}` for none, and panics at startup.

What would change this: types for the front end generated from the endpoints, which needs typed inputs and outputs.

## Document: lists with the related row

One line in the declaration, with the relation from above and `json:"course,omitempty"`:

```go
Scope(func(c *gin.Context, q *gorm.DB) *gorm.DB { return q.Preload("Course") })
```

- Measured: 3 statements for 20 rows (count, page, courses); 2 for one row. By hand this easily becomes a query for
  each row.
- Each relation costs one statement, by primary key. No index is needed besides that.
- The answer to a create or an update does not have the related row, and an update loads it once for nothing. A
  `With("Course")` would fix both in about 15 lines. Build it when a front end needs it.
- The related row shows every field that its `json` tags show. To show fewer, point to a smaller type of the same table:

```go
type CourseRef struct {
	ID        uint64         `json:"id"`
	TenantID  int64          `json:"-"`
	DeletedAt gorm.DeletedAt `json:"-"`
	Title     string         `json:"title"`
}

func (CourseRef) TableName() string { return "courses" }
```

Two traps, both measured. Without `-:migration` on the relation, `AutoMigrate` takes the small type for the table: a
`size:30` in it changed `varchar(100)` to `varchar(30)`. Without `TenantID`, the guard refuses the read and the endpoint
answers 500. Without `DeletedAt`, deleted courses are shown and
accepted as parents (both measured): the parent check reads the type that the relation names.

## Document: many-to-many

The link is a row of its own, and a resource like any other:

```go
type Enrollment struct {
	ID       uint64 `json:"id" gorm:"primaryKey"`
	TenantID int64  `json:"-" gorm:"not null;index;uniqueIndex:idx_enrollment,priority:1;index:idx_enrollments_member_id,priority:1"`
	CourseID uint64 `json:"courseId" gorm:"not null;uniqueIndex:idx_enrollment,priority:2" crud:"create" binding:"required"`
	MemberID uint64 `json:"memberId" gorm:"not null;uniqueIndex:idx_enrollment,priority:3;index:idx_enrollments_member_id,priority:2" crud:"create" binding:"required"`
}

crud.New[Enrollment]().Only(crud.List, crud.Create, crud.Delete).Filter("course_id", "member_id")
```

- The unique index makes joining twice a 409. The two filters answer "who is in this course" and "which courses has this
  member"; each needs its index, and `crudtest` fails without it.
- **No `DeletedAt` in a link table.** Measured: after leaving, joining again is a 200 without it and a 409 with it,
  because the deleted row still holds the unique key.
- With a declared relation to each side, both parents are checked.
- A link with rules of its own ("a course keeps at least one owner") is not this. Write those endpoints by hand and lock
  the parent row first, in every transaction that changes its links. The pilot's two link tables are both of this kind.

No plain many-to-many with endpoints was found in existing code, so a special form would serve nothing yet.

## Document: filter over two relations

The lessons of a teacher, where the teacher is a column of the course:

```go
Scope(func(c *gin.Context, q *gorm.DB) *gorm.DB {
	if s, ok := c.GetQuery("teacherId"); ok {
		id, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			_ = q.AddError(api.Invalid("teacherId", "must be a number"))
			return q
		}
		q = q.Where("course_id IN (?)", db.WithContext(c.Request.Context()).Model(&Course{}).Select("id").Where("teacher_id = ?", id))
	}
	return q
})
```

- Parse the value. MariaDB reads the text `abc` as 0, and the client would get the lessons of teacher 0 instead of a 422.
- `db` is the guarded handle, with the context of the request. The guard refuses a subquery without it.
- Indexes: `(tenant_id, teacher_id)` on courses and `(tenant_id, course_id)` on lessons. `crudtest` does not check these.
- Measured with 2,000 courses and 100,000 lessons, 500 of them the teacher's: 2 statements, 4 ms together, both tables
  read through these indexes. The list without a filter takes 63 to 91 ms, most likely for the count.

Filters of this kind are rare in existing code. Most that cross a relation match encrypted or normalised values, which no
declaration would cover. No filter over three relations was found; such a list is a hand-written endpoint.

## Not built: no delete while there are children

Existing code hardly ever needs it. With real foreign keys and no soft deletion the database does it:
the delete is a 409 today (measured). With soft deletion the parent goes and the children stay, and lists show them
without it. Where that is wrong, write the delete by hand: lock the parent, count the children, delete; and lock the
parent in the create of a child too.

## Measured after the approval: a parent deleted while a child is created

The parent was deleted by another connection after the look-up and before the insert:

| The parent is | Foreign key | MariaDB 10.6 | MariaDB 11.8 |
|---|---|---|---|
| deleted softly or really | no | 200, the child is stored without a parent | the same |
| deleted softly | yes | 200, the child is stored without a parent | 500 (error 1020), nothing stored |
| really deleted | yes | 409, nothing stored | 500 (error 1020), nothing stored |

11.8 differs because `innodb_snapshot_isolation` is on by default there. A create that starts after the delete is a 422 in
every case. The README says so; `crud` does not prevent it.

## Not verified

- Deletes by hand as described above were not tried.
- The numbers for `api.Handle` come from one service.

## Built differently from the proposal

- `crud` keeps its own `answer`. It also turns database errors into a 409, and with `api.Answer` the next published
  `crud` would not compile against the version of `api` that its `go.mod` names. It would save three lines.
- `Mount` also panics if a relation with more than one column has a column that the client may write: `crud` checks
  parents by one column only.
- `qt` writes no relation and its next steps are unchanged. Its rules say how to declare one.
- `crud` grew by 38 code lines.
