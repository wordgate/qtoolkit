package tenant

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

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
	tables sync.Map // name -> *tenantColumn, nil if the table has none
}

// tenantColumn is the tenant_id column as the database has it.
type tenantColumn struct {
	dataType, columnType, charset string
	size                          int // in characters
}

// fits reports whether the column stores id as it is, also without strict mode,
// where the server cuts, clamps and converts.
func (c *tenantColumn) fits(id any) bool {
	s, isText := text(id)
	if !isText {
		bits := map[string]int{"tinyint": 8, "smallint": 16, "mediumint": 24, "int": 32, "bigint": 64}[c.dataType]
		if bits == 0 {
			return false
		}
		var err error
		if strings.Contains(c.columnType, "unsigned") {
			_, err = strconv.ParseUint(s, 10, bits)
		} else {
			_, err = strconv.ParseInt(s, 10, bits)
		}
		return err == nil
	}
	if len(s) > c.size || c.charset == "utf8mb4" && !utf8.ValidString(s) || c.charset != "" && c.charset != "utf8mb4" && strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 }) {
		return false
	}
	switch c.dataType {
	case "char": // drops spaces at the end
		return !strings.HasSuffix(s, " ")
	case "binary": // fills up with zeros
		return len(s) == c.size
	}
	return strings.HasPrefix(c.dataType, "var") || strings.HasSuffix(c.dataType, "text") || strings.HasSuffix(c.dataType, "blob")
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
		if err := gd.check(stmt, write); err != nil {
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
	col, err := gd.lookUp(stmt)
	if err != nil {
		return err
	}
	if f := column(stmt.Schema); f != nil {
		if f.DBName != "tenant_id" || col == nil { // another model of the table could not be recognized
			return fmt.Errorf("%w: the tenant column of %s must be tenant_id, not %s", ErrUnsafe, stmt.Schema.Table, f.DBName)
		}
		id, err := tenantOf(stmt, f)
		if err == nil && !col.fits(id) {
			err = fmt.Errorf("%w: the id does not fit %s.tenant_id, a %s", ErrNoTenant, stmt.Schema.Table, col.columnType)
		}
		return err
	}
	if write && joinsTenants(stmt.Schema) { // reading is for Preload
		return fmt.Errorf("%w: the links in %s have no tenant; give them a model with a TenantID", ErrUnsafe, stmt.Schema.Table)
	}
	if col != nil {
		return fmt.Errorf("%w: %s has a tenant_id, %s does not", ErrUnsafe, stmt.Schema.Table, stmt.Schema.Name)
	}
	return nil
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

var tableName = regexp.MustCompile(`^([A-Za-z0-9_$]+\.)?[A-Za-z0-9_$]+$`)

// lookUp asks the database for the tenant_id column of the statement's table. A
// model without a tenant can have a table with one, as a second, smaller model of
// the same table. A name that the database would not find as it is written is
// refused, not taken for a table without a tenant.
func (gd *guard) lookUp(stmt *gorm.Statement) (*tenantColumn, error) {
	table := stmt.Schema.Table
	if col, ok := gd.tables.Load(table); ok {
		return col.(*tenantColumn), nil
	}
	if !tableName.MatchString(table) {
		return nil, fmt.Errorf("%w: the table name %q may have letters, digits, _, $ and one dot", ErrUnsafe, table)
	}
	db, name, ok := strings.Cut(table, ".")
	if !ok {
		db, name = "", table
	}
	// One row of any column tells that there is a table; the tenant's comes first.
	var col tenantColumn
	var found bool
	err := stmt.ConnPool.QueryRowContext(stmt.Context, "SELECT column_name = 'tenant_id', data_type, column_type, "+
		"COALESCE(character_set_name, ''), LEAST(COALESCE(character_maximum_length, 0), 65535) FROM information_schema.columns "+
		"WHERE table_schema = COALESCE(NULLIF(?, ''), DATABASE()) AND table_name = ? ORDER BY 1 DESC LIMIT 1", db, name).
		Scan(&found, &col.dataType, &col.columnType, &col.charset, &col.size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: there is no table %s", ErrUnsafe, table)
	}
	if err != nil {
		return nil, fmt.Errorf("tenant: looking for %s.tenant_id: %w", table, err)
	}
	own := &col
	if !found {
		own = nil
	}
	gd.tables.Store(table, own)
	return own, nil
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
