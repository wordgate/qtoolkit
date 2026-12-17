package tenant

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// fence is the plugin that keeps models with a tenant off the shared handle.
// Raw SQL passes, Lint looks for that.
type fence struct{}

func (fence) Name() string { return "tenant:fence" }

func (fence) Initialize(g *gorm.DB) error {
	check := func(d *gorm.DB) {
		stmt := d.Statement
		if stmt.Schema == nil || stmt.SQL.Len() > 0 || bypassed(stmt.Context) {
			return
		}
		if column(stmt.Schema) != nil || joinedTenant(stmt) {
			refuse(d, fmt.Errorf("%w: %s on the shared handle, use the one from tenant.Guard", ErrUnsafe, stmt.Schema.Name))
		}
	}
	cb := g.Callback()
	return errors.Join(
		cb.Query().Before("gorm:query").Register("tenant:fence", check),
		cb.Row().Before("gorm:row").Register("tenant:fence", withErrRow(check)),
		cb.Create().Before("gorm:create").Register("tenant:fence", check),
		cb.Update().Before("gorm:update").Register("tenant:fence", check),
		cb.Delete().Before("gorm:delete").Register("tenant:fence", check),
	)
}

// joinedTenant reports whether Joins("A.B") reads a model with a tenant.
func joinedTenant(stmt *gorm.Statement) bool {
	for _, join := range stmt.Joins {
		var s *schema.Schema = stmt.Schema
		for name := range strings.SplitSeq(join.Name, ".") {
			rel := s.Relationships.Relations[name]
			if rel == nil {
				break
			}
			if s = rel.FieldSchema; column(s) != nil {
				return true
			}
		}
	}
	return false
}

// withErrRow makes DB.Row return the error of a refused statement: gorm would
// return nil, and Scan on that panics.
func withErrRow(run func(*gorm.DB)) func(*gorm.DB) {
	return func(d *gorm.DB) {
		run(d)
		if rows, _ := d.Get("rows"); d.Error != nil && rows != true {
			db := sql.OpenDB(failing{d.Error})
			defer db.Close()
			d.Statement.Dest = db.QueryRowContext(context.Background(), "")
		}
	}
}

type failing struct{ err error }

func (f failing) Connect(context.Context) (driver.Conn, error) { return nil, f.err }
func (failing) Driver() driver.Driver                          { return nil }
