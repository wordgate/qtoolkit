package gen

import (
	"errors"
	"fmt"
	"go/token"
	"regexp"
	"slices"
	"strings"
)

// model is everything the templates need.
type model struct {
	Name         string // Go type name
	Pkg          string
	Path         string // URL path, for the doc comment
	TableName    string // set only when GORM would not derive it
	Fields       []Field
	Filters      []string // columns
	Actions      []string
	Tenant       bool
	HasCreatedAt bool
}

// Names the generated files already use at package level.
var taken = []string{"Resource", "valid", "beforeSave", "ptr", "seq"}

var (
	ops       = []string{"list", "get", "create", "update", "delete"}
	actionRe  = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
	typeNameR = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
)

func build(o Options) (*model, error) {
	if !typeNameR.MatchString(o.Name) {
		return nil, fmt.Errorf("name %q: want letters, digits and _, starting with a letter", o.Name)
	}
	m := &model{Name: pascal(o.Name), Pkg: strings.ToLower(strings.ReplaceAll(o.Name, "_", "")), Tenant: o.Tenant}
	if token.IsKeyword(m.Pkg) {
		return nil, fmt.Errorf("name %q: %q is a Go keyword", o.Name, m.Pkg)
	}
	if slices.Contains(taken, m.Name) {
		return nil, fmt.Errorf("name %q: %q is reserved for the generated code", o.Name, m.Name)
	}
	if o.Tenant {
		// Without the guard a tenant model would be served unscoped, and a
		// column-level unique would span tenants. Both are decided with the
		// tenant module.
		return nil, errors.New("tenant: not supported yet")
	}
	if o.Table != "" && len(o.Fields) > 0 {
		return nil, errors.New("table and fields exclude each other: give one")
	}
	if o.Table != "" {
		return nil, errors.New("table: not supported yet")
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

	for _, a := range o.Actions {
		switch {
		case !actionRe.MatchString(a), token.IsKeyword(a):
			return nil, fmt.Errorf("action %q: want a lower camelCase identifier that is not a Go keyword", a)
		case slices.Contains(ops, a):
			return nil, fmt.Errorf("action %q has the name of an operation", a)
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
		fs = append(fs, Field{Name: "TenantID", Column: "tenant_id", JSON: "tenantId", GoType: "uint64", Gorm: []string{"not null", "index"}, Hidden: true})
	}
	return fs
}
