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
- Text ids match byte by byte, whatever the collation.

The shared handle refuses models with a `TenantID` from then on.

## Refused, and what to do instead

| Refused | Instead |
|---|---|
| `Raw`, `Exec`, `Table()` on another table, create from a map | a model, or `Bypass` |
| joins | `Preload`, or `Where("id IN (?)", s.WithContext(ctx).Model(&Lesson{}).Select("course_id"))` |
| a subquery from the shared handle or as text | build it on the guarded handle, with the context |
| string literals, comments, `;` and non-ASCII text in a fragment | parameters |
| `Save` of a row that is not there or not changed, upserts | `Updates`, `Create`, `OnConflict{DoNothing: true}` |
| storing associations along with a row, `Association().Append` | create each row with its foreign key |
| changing links of a `many2many` without a model | a join model with a `TenantID` |
| index hints, `INSERT IGNORE` | |

For a migration or a report over all tenants:

```go
ctx = tenant.Bypass(ctx, "monthly report") // logs the reason
```

## Not stopped

- Raw SQL, `Table()` into maps, text fragments, and a second model of a tenant's table without a `TenantID`, all on the **shared** handle; and the `*sql.DB` under either handle. `tenant.Lint(t, "..")` in a test reports each `Raw` and `Exec` outside of a function that calls `Bypass`; `crudtest.Tenants` runs it.
- A `tenant_id` column added while the process runs: the guarded handle looks once per table.
- Views and stored functions that read a tenant's table.
- A unique index without `tenant_id` tells a tenant that a value is taken by another one.

Callbacks and plugins of the shared handle are not taken over; register them on the guarded one with `s.Use`.

No configuration.
