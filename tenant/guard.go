package tenant

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

// Guard opens a second handle on g's connections, with g's configuration. Its
// statements see and change only the rows of the tenant in their context, and
// fail without one. Models without a tenant column work as usual.
//
// g stays as it was for migrations, raw SQL and models without a tenant, but
// from now on refuses models with one. Callbacks and plugins of g are not taken
// over.
func Guard(g *gorm.DB) (*gorm.DB, error) {
	dialector, ok := g.Dialector.(*mysql.Dialector)
	if !ok {
		return nil, fmt.Errorf("tenant: %s is not supported, only gorm's MySQL driver", g.Dialector.Name())
	}
	// Open closes the pool when it fails, prepares statements a second time and
	// logs each replaced callback: it gets a pool without Close, and the real
	// settings come back afterwards.
	dc, cfg := *dialector.Config, *g.Config
	dc.Conn = struct{ gorm.ConnPool }{g.Statement.ConnPool}
	cfg.ClauseBuilders, cfg.Plugins, cfg.PrepareStmt, cfg.Logger = maps.Clone(g.ClauseBuilders), nil, false, logger.Discard
	s, err := gorm.Open(mysql.New(dc), &cfg)
	if err != nil {
		return nil, err
	}
	s.ConnPool, s.Statement.ConnPool = g.ConnPool, g.Statement.ConnPool

	var gd guard
	cb := s.Callback()
	query, row, create, update, del, raw := cb.Query(), cb.Row(), cb.Create(), cb.Update(), cb.Delete(), cb.Raw()
	for _, name := range slices.Concat(query.Clauses, create.Clauses, update.Clauses, del.Clauses) {
		s.ClauseBuilders[name] = checked(name, g.ClauseBuilders[name])
	}
	err = errors.Join(
		query.Replace("gorm:query", gd.scoped(false, query.Clauses, query.Get("gorm:query"))),
		row.Replace("gorm:row", withErrRow(gd.scoped(false, query.Clauses, row.Get("gorm:row")))),
		create.Replace("gorm:create", gd.scoped(true, create.Clauses, stamped(create.Get("gorm:create")))),
		update.Replace("gorm:update", gd.scoped(true, update.Clauses, keepTenant(update.Get("gorm:update")))),
		del.Replace("gorm:delete", gd.scoped(true, del.Clauses, del.Get("gorm:delete"))),
		raw.Replace("gorm:raw", onlySavepoints(raw.Get("gorm:raw"))),
	)
	if err != nil {
		return nil, err
	}
	s.PrepareStmt, s.Logger = g.PrepareStmt, g.Logger

	if err := g.Use(fence{}); err != nil && !errors.Is(err, gorm.ErrRegistered) {
		return nil, err
	}
	return s, nil
}

// column returns the tenant column of a model, or nil.
func column(s *schema.Schema) *schema.Field {
	for _, name := range []string{"TenantID", "tenant_id"} {
		if f := s.LookUpField(name); f != nil && f.DBName != "" {
			return f
		}
	}
	return nil
}

// tenantOf returns the tenant of the statement as a value of the column's Go type.
func tenantOf(stmt *gorm.Statement, f *schema.Field) (any, error) {
	in, ok := From(stmt.Context)
	if !ok {
		return nil, ErrNoTenant
	}
	row := reflect.New(stmt.Schema.ModelType).Elem()
	want, _ := text(in)
	if want == "" || f.Set(stmt.Context, row, in) != nil {
		return nil, fmt.Errorf("%w: %T is not a value for %s.%s", ErrNoTenant, in, stmt.Schema.Table, f.DBName)
	}
	out := f.ReflectValueOf(stmt.Context, row)
	for out.Kind() == reflect.Pointer && !out.IsNil() {
		out = out.Elem()
	}
	// gorm's conversion wraps numbers that do not fit and reads "010" as 8.
	if got, _ := text(out.Interface()); out.IsZero() || got != want {
		return nil, fmt.Errorf("%w: %T is not a value for %s.%s", ErrNoTenant, in, stmt.Schema.Table, f.DBName)
	}
	return out.Interface(), nil
}

// text returns what a tenant id reads as, whatever its Go type, and whether the
// database gets it as text.
func text(id any) (s string, isText bool) {
	rv := reflect.ValueOf(id)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return "", false
		}
		rv = rv.Elem()
	}
	id = rv.Interface()
	if valuer, ok := id.(driver.Valuer); ok {
		id, _ = valuer.Value()
	}
	if b, ok := id.([]byte); ok {
		return string(b), true
	}
	return fmt.Sprint(id), reflect.ValueOf(id).Kind() == reflect.String
}

type guard struct {
	owned sync.Map // table name -> whether it has a tenant_id column
}

// scoped runs one of gorm's statement callbacks with the clauses gorm would
// build by itself, after checking that the guard can scope the model. The
// condition is written by the clause builders, see checked.
func (gd *guard) scoped(write bool, clauses []string, run func(*gorm.DB)) func(*gorm.DB) {
	return func(d *gorm.DB) {
		stmt := d.Statement
		if bypassed(stmt.Context) {
			run(d)
			return
		}
		if d.Error != nil {
			refuse(d, nil)
			return
		}
		if err := gd.check(d.Statement, write); err != nil {
			refuse(d, err)
			return
		}
		stmt.BuildClauses = clauses
		if _, ok := stmt.Clauses["WHERE"]; !ok && column(stmt.Schema) != nil {
			stmt.Clauses["WHERE"] = clause.Clause{Name: "WHERE"}
			defer func() {
				if stmt.Clauses["WHERE"].Expression == nil {
					delete(stmt.Clauses, "WHERE")
				}
			}()
		}
		run(d)
		if d.Error != nil {
			refuse(d, nil)
		} else if d.DryRun && strings.HasPrefix(stmt.SQL.String(), "SELECT") {
			stmt.WriteString(endMark)
		}
	}
}

// refuse records err. A dry run may be a subquery, whose error gorm drops: it
// leaves SQL that the statement around it refuses in turn.
func refuse(d *gorm.DB, err error) {
	_ = d.AddError(err)
	if d.DryRun {
		d.Statement.SQL.Reset()
		d.Statement.Vars = nil
		d.Statement.WriteString("SELECT refused")
	}
}

// check reports why the guard cannot scope the statement.
func (gd *guard) check(stmt *gorm.Statement, write bool) error {
	switch {
	case stmt.SQL.Len() > 0:
		return fmt.Errorf("%w: raw SQL needs tenant.Bypass", ErrUnsafe)
	case stmt.Schema == nil:
		return fmt.Errorf("%w: no model", ErrUnsafe)
	}
	if f := column(stmt.Schema); f != nil {
		if f.DBName != "tenant_id" { // hasTenant could not recognize the table
			return fmt.Errorf("%w: the tenant column of %s must be tenant_id, not %s", ErrUnsafe, stmt.Schema.Table, f.DBName)
		}
		_, err := tenantOf(stmt, f)
		return err
	}
	if write && joinsTenants(stmt.Schema) { // reading is for Preload
		return fmt.Errorf("%w: the links in %s have no tenant; give them a model with a TenantID", ErrUnsafe, stmt.Schema.Table)
	}
	owned, err := gd.hasTenant(stmt)
	if err == nil && owned {
		err = fmt.Errorf("%w: %s has a tenant_id, %s does not", ErrUnsafe, stmt.Schema.Table, stmt.Schema.Name)
	}
	return err
}

// joinsTenants reports whether s is a join table that gorm made up for a
// many2many relation of a tenant's model.
func joinsTenants(s *schema.Schema) bool {
	if s.ModelType.Name() != "" {
		return false
	}
	for _, rel := range s.Relationships.Relations {
		if column(rel.FieldSchema) != nil {
			return true
		}
	}
	return false
}

// hasTenant asks the database whether the table of a model without a tenant has
// one after all, as with a second, smaller model of the same table.
func (gd *guard) hasTenant(stmt *gorm.Statement) (bool, error) {
	table := stmt.Schema.Table
	if owned, ok := gd.owned.Load(table); ok {
		return owned.(bool), nil
	}
	db, name, ok := strings.Cut(table, ".")
	if !ok {
		db, name = "", table
	}
	var n int
	err := stmt.ConnPool.QueryRowContext(stmt.Context, "SELECT COUNT(*) FROM information_schema.columns "+
		"WHERE table_schema = COALESCE(NULLIF(?, ''), DATABASE()) AND table_name = ? AND column_name = 'tenant_id'", db, name).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("tenant: looking for %s.tenant_id: %w", table, err)
	}
	gd.owned.Store(table, n > 0)
	return n > 0, nil
}

// stamped writes the tenant into the rows before they are stored. The VALUES
// builder does the same in the SQL, whatever the caller selects or omits.
func stamped(run func(*gorm.DB)) func(*gorm.DB) {
	return func(d *gorm.DB) {
		stmt := d.Statement
		f := column(stmt.Schema)
		if f == nil || bypassed(stmt.Context) {
			run(d)
			return
		}
		from := reflect.TypeOf(stmt.Dest)
		for from.Kind() == reflect.Pointer || from.Kind() == reflect.Slice || from.Kind() == reflect.Array {
			from = from.Elem()
		}
		if from != stmt.Schema.ModelType {
			refuse(d, fmt.Errorf("%w: creating a %s from a %s", ErrUnsafe, stmt.Schema.Name, from))
			return
		}
		id, err := tenantOf(stmt, f)
		_ = d.AddError(err)
		set := func(row reflect.Value) {
			if row = reflect.Indirect(row); row.CanAddr() {
				_ = d.AddError(f.Set(stmt.Context, row, id))
			}
		}
		if rows := stmt.ReflectValue; rows.Kind() == reflect.Struct {
			set(rows)
		} else {
			for i := range rows.Len() {
				set(rows.Index(i))
			}
		}
		run(d)
	}
}

// keepTenant leaves the tenant column out of an update.
func keepTenant(run func(*gorm.DB)) func(*gorm.DB) {
	return func(d *gorm.DB) {
		if f := column(d.Statement.Schema); f != nil && !bypassed(d.Statement.Context) {
			omits := d.Statement.Omits
			defer func() { d.Statement.Omits = omits }()
			d.Statement.Omits = append(slices.Clip(omits), f.DBName)
		}
		run(d)
	}
}

var savepoint = regexp.MustCompile(`^(SAVEPOINT|ROLLBACK TO SAVEPOINT) \w+$`)

// onlySavepoints refuses Exec, except for what gorm's nested transactions use.
func onlySavepoints(run func(*gorm.DB)) func(*gorm.DB) {
	return func(d *gorm.DB) {
		if !bypassed(d.Statement.Context) && !savepoint.MatchString(d.Statement.SQL.String()) {
			_ = d.AddError(fmt.Errorf("%w: raw SQL needs tenant.Bypass", ErrUnsafe))
		}
		run(d)
	}
}
