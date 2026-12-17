# tenant

One tenant per row on one MySQL or MariaDB database, enforced under GORM. Who belongs to which tenant stays in the service.

```go
g, _ := gorm.Open(mysql.Open(dsn), cfg) // shared: migrations, models without a tenant
s, err := tenant.Guard(g)               // guarded: everything with a tenant

type Course struct {
	ID       int64
	TenantID int64 `gorm:"not null;index"` // puts the model under the guard; the column must be tenant_id
	Title    string
}

api := r.Group("/api", signIn, tenant.Bind(func(c *gin.Context) (any, error) {
	return tenantOfUser(c) // checks the membership; an error answers 403
}))
crud.New[Course]().Mount(api, "/courses", s)

s.WithContext(tenant.With(ctx, id)).Find(&courses) // outside of a request
```

On the guarded handle:

- Reads, updates and deletes get `tenant_id = ?`, with the caller's conditions in parentheses behind it. Creates get the tenant, whatever the row says.
- No tenant in the context, a zero one, or one that does not fit the column: `tenant.ErrNoTenant`.
- Anything that could reach another tenant's row: `tenant.ErrUnsafe`, and the statement is not run.
- Text ids match byte by byte, whatever the collation. An id that the real column would cut, clamp or convert is refused, also without strict mode: integers need an integer column, texts a text or binary one.
- A subquery belongs to the tenant of its context, and goes into statements of the same tenant and the same guarded handle only: call `Guard` once per database.
- Each condition is a group: an `OR` in one `Where` does not cancel the next `Where`, however it is written.

The shared handle refuses models with a `TenantID` from then on.

## Refused, and what to do instead

The server tests conditions in the order it likes, also on the rows of other tenants: with an index on `title`, a condition on `title` comes before the one on `tenant_id`. A function there could copy a row, fail or sleep depending on it. So conditions are plain comparisons, and this is a list of what is allowed: columns of the model, parameters, `TRUE`, `FALSE`, `NULL`, `= <> != < > <= >= <=>`, `IN`, `BETWEEN`, `LIKE` with `ESCAPE`, `IS NULL`, subqueries in `IN` and `EXISTS`, `AND`, `OR`, `NOT` and parentheses. `Select`, `Order`, `Group` and the values of an update may use functions and arithmetic.

| Refused | Instead |
|---|---|
| a function, arithmetic, a number or `REGEXP` in `Where`: `DATE(created_at) = ?`, `credits + 1 > ?`, `id = 1` | a range (`created_at >= ? AND created_at < ?`), a stored column, a parameter, or `Select` the expression and check it in Go |
| `Where("1 = 1")` | `Where("TRUE")` or `AllowGlobalUpdate` |
| `Having` on a column or an alias | on `COUNT`, `SUM`, `MIN`, `MAX` or `AVG` of a column; a condition on a column goes into `Where` |
| a word that is no column of the model, as in a condition that links a subquery to the outer row | `Where("id IN (?)", s.WithContext(ctx).Model(&Lesson{}).Select("course_id"))` |
| a subquery that selects an expression | select a column, or an aggregate of one |
| a subquery as a single value: `credits > (?)` | `IN (?)`, `EXISTS (?)`, or read the value first |
| a subquery in a create, update or delete | read the values first (`Pluck`), in the same transaction if it matters |
| comparing a column with a value of another type in an update or delete: a text with `5`, a number with `"abc"` | a value of the column's type |
| `Order("id LIMIT 5")`, `Group("title HAVING ...")` and the like | `Limit`, `Having`, `clause.Locking` |
| a subquery of another tenant, of no tenant, under `Bypass`, from the shared handle or as text | build it on the guarded handle, with the same context |
| string literals, comments, `;` and non-ASCII text in a fragment | parameters |
| `Raw`, `Exec`, `Table()` on another table, create from a map | a model, or `Bypass` |
| joins | `Preload`, or a subquery in `Where` |
| `Save` of a row that is not there or not changed, upserts | `Updates`, `Create`, `OnConflict{DoNothing: true}` |
| storing associations along with a row, `Association().Append` | create each row with its foreign key |
| changing links of a `many2many` without a model | a join model with a `TenantID` |
| a table name with quotes, spaces or an alias; a table that is not there | the plain name, optionally with the schema in front |
| index hints, `INSERT IGNORE` | |

For a migration or a report over all tenants:

```go
ctx = tenant.Bypass(ctx, "monthly report") // logs the reason
```

## Not stopped

- Raw SQL, `Table()` into maps, text fragments, and a second model of a tenant's table without a `TenantID`, all on the **shared** handle; and the `*sql.DB` under either handle. `tenant.Lint(t, "..")` in a test reports each `Raw` and `Exec` outside of a function that calls `Bypass`; `crudtest.Tenants` runs it.
- How long a comparison takes, which locks it takes, and which of the own rows come first without an `Order`, can depend on the rows of others in a shared index. An index that starts with `tenant_id` helps.
- `Group` and `Order` of a subquery may use functions on a column of the outer row. In the tests the server ran them on own rows only.
- A foreign key accepts the id of another tenant's row, which also tells that the row is there. A composite key (`tenant_id`, `x_id`) stops it.
- A `many2many` join model without a `TenantID` is a table without tenants.
- A `tenant_id` column added or changed while the process runs: the guarded handle looks once per table.
- Views and stored functions that read a tenant's table.
- A unique index without `tenant_id` tells a tenant that a value is taken by another one.

The rules about conditions come from attacks on small tables on MariaDB 10.6 and 11.8, which the tests repeat. That is evidence, not a proof: another version or other data can lead to other plans.

Callbacks and plugins of the shared handle are not taken over; register them on the guarded one with `s.Use`.

No configuration.
