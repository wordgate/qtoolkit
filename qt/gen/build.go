package gen

import (
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strings"
)

// model is everything the templates need.
type model struct {
	Name           string // Go type name
	Pkg            string
	Path           string // URL path, for the doc comment
	TableName      string // set only when GORM would not derive it
	Fields         []Field
	Filters        []string // columns
	Actions        []string
	Tenant         bool
	HasCreatedAt   bool
	Warnings       []string // columns that AutoMigrate would change
	TenantType     string   // Go type of TenantID, when there is one
	MissingIndexes []string // statements for the indexes the list needs
	// Unique indexes of a tenant table that do not start with tenant_id.
	TenantWarnings []string
}

// Names the generated files already use at package level.
var taken = []string{"Resource", "valid", "beforeSave", "ptr", "seq"}

// Import names of the generated files.
var imported = []string{"context", "gorm", "crud", "time", "json", "fmt", "atomic", "testing", "crudtest"}

var (
	ops       = []string{"list", "get", "create", "update", "delete"}
	actionRe  = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
	typeNameR = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
)

func build(o Options) (*model, error) { return buildFrom(o, readTable) }

// buildFrom reads table columns through read, so tests can supply them.
func buildFrom(o Options, read func(dsn, table string) (*tableInfo, error)) (*model, error) {
	if !typeNameR.MatchString(o.Name) {
		return nil, fmt.Errorf("name %q: want letters, digits and _, starting with a letter", o.Name)
	}
	m := &model{Name: pascal(o.Name), Pkg: strings.ToLower(strings.ReplaceAll(o.Name, "_", "")), Tenant: o.Tenant}
	if token.IsKeyword(m.Pkg) || m.Pkg == "main" {
		return nil, fmt.Errorf("name %q: %q is a Go keyword", o.Name, m.Pkg)
	}
	if slices.Contains(taken, m.Name) {
		return nil, fmt.Errorf("name %q: %q is reserved for the generated code", o.Name, m.Name)
	}
	if o.Table != "" && len(o.Fields) > 0 {
		return nil, errors.New("table and fields exclude each other: give one")
	}
	if o.Table == "" && len(o.Writable) > 0 {
		return nil, errors.New("writable goes with table; a field is writable unless it says create or readonly")
	}
	if o.Table != "" {
		info, err := read(o.DSN, o.Table)
		if err != nil {
			return nil, err
		}
		if err := fromColumns(m, o.Table, info, o.Writable); err != nil {
			return nil, err
		}
		return withActions(m, o.Actions)
	}

	if o.Tenant {
		m.TenantType = "uint64"
	}
	m.Fields = standardFields(o.Tenant)
	m.HasCreatedAt = true
	for _, arg := range o.Fields {
		f, err := parseField(arg)
		if err != nil {
			return nil, err
		}
		for _, g := range m.Fields {
			if g.Name == f.Name || g.Column == f.Column || g.JSON == f.JSON && !g.Hidden {
				return nil, fmt.Errorf("field %q: duplicates %s", arg, g.Name)
			}
		}
		m.Fields = append(m.Fields, *f)
		if f.Filter {
			m.Filters = append(m.Filters, f.Column)
		}
	}
	m.Path = tableName(m.Name)
	if o.Tenant {
		perTenant(m)
	}
	indexes(m)
	return withActions(m, o.Actions)
}

// perTenant turns each unique rule into a unique index that starts with
// tenant_id: a global one would tell a tenant that another holds the value.
func perTenant(m *model) {
	tenantID := slices.IndexFunc(m.Fields, func(f Field) bool { return f.Name == "TenantID" })
	for i := range m.Fields {
		f := &m.Fields[i]
		at := slices.Index(f.Gorm, "unique")
		if at < 0 {
			continue
		}
		name := "uni_" + m.Path + "_" + f.Column
		f.Gorm[at] = "uniqueIndex:" + name + ",priority:2"
		m.Fields[tenantID].Gorm = append(m.Fields[tenantID].Gorm, "uniqueIndex:"+name+",priority:1")
	}
}

// indexes gives the list the indexes its queries use: it sorts by created_at
// within a tenant, and a filter column narrows first. InnoDB appends the
// primary key to each, so ORDER BY created_at DESC, id DESC reads one backwards.
// A filter field that is unique already has an index that starts with it.
func indexes(m *model) {
	at := func(name string) *Field {
		return &m.Fields[slices.IndexFunc(m.Fields, func(f Field) bool { return f.Name == name })]
	}
	created, tenantID := at("CreatedAt"), (*Field)(nil)
	if m.Tenant {
		tenantID = at("TenantID")
	}
	tag := func(f *Field, name string, priority int) {
		f.Gorm = append(f.Gorm, fmt.Sprintf("index:%s,priority:%d", name, priority))
	}
	lead := func(name string) int { // the priority of the field after the tenant
		if tenantID == nil {
			return 1
		}
		tag(tenantID, name, 1)
		return 2
	}
	name := "idx_" + m.Path + "_created_at"
	tag(created, name, lead(name))
	for i := range m.Fields {
		f := &m.Fields[i]
		if !f.Filter || f.Unique {
			continue
		}
		f.Gorm = slices.DeleteFunc(f.Gorm, func(g string) bool { return g == "index" })
		name := "idx_" + m.Path + "_" + f.Column
		n := lead(name)
		tag(f, name, n)
		tag(created, name, n+1)
	}
}

func withActions(m *model, actions []string) (*model, error) {
	for _, a := range actions {
		switch {
		case !actionRe.MatchString(a), token.IsKeyword(a):
			return nil, fmt.Errorf("action %q: want a lower camelCase identifier that is not a Go keyword", a)
		case slices.Contains(ops, a):
			return nil, fmt.Errorf("action %q has the name of an operation", a)
		case a == "init", types.Universe.Lookup(a) != nil, slices.Contains(imported, a):
			return nil, fmt.Errorf("action %q: the name is predeclared, an import name or init", a)
		case slices.Contains(taken, a):
			return nil, fmt.Errorf("action %q: the name is used by the generated code", a)
		case slices.Contains(m.Actions, a):
			return nil, fmt.Errorf("action %q given twice", a)
		}
		m.Actions = append(m.Actions, a)
	}
	return m, nil
}

func standardFields(tenant bool) []Field {
	fs := []Field{
		{Name: "ID", Column: "id", JSON: "id", GoType: "uint64", Gorm: []string{"primaryKey"}},
		{Name: "CreatedAt", Column: "created_at", JSON: "createdAt", GoType: "time.Time"},
		{Name: "UpdatedAt", Column: "updated_at", JSON: "updatedAt", GoType: "time.Time"},
		{Name: "DeletedAt", Column: "deleted_at", JSON: "deletedAt", GoType: "gorm.DeletedAt", Gorm: []string{"index"}, Hidden: true},
	}
	if tenant {
		fs = append(fs, Field{Name: "TenantID", Column: "tenant_id", JSON: "tenantId", GoType: "uint64", Gorm: []string{"not null"}, Hidden: true})
	}
	return fs
}
