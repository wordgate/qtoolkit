package gen

import (
	"bytes"
	"embed"
	"fmt"
	"go/format"
	"path"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"gorm.io/gorm/schema"
)

//go:embed templates/*.tmpl
var templates embed.FS

var tmpl = template.Must(template.New("").Funcs(template.FuncMap{"pascal": pascal}).ParseFS(templates, "templates/*.tmpl"))

// File is one generated file. Status is created, exists or dry-run. Content is
// empty for a file that exists.
type File struct {
	Path, Status, Content string
	Tenant                bool // the resource is a tenant resource, also when its files exist
}

func tableName(typeName string) string {
	return schema.NamingStrategy{}.TableName(typeName)
}

// URLPath is the path the resource is mounted at, without the slash in front.
func URLPath(o Options) string {
	if o.Table != "" {
		return strings.ReplaceAll(o.Table, "_", "-")
	}
	return strings.ReplaceAll(tableName(pascal(o.Name)), "_", "-")
}

func (m *model) PathLit() string { return strings.ReplaceAll(m.Path, "_", "-") }

func (m *model) TableLit() string { return strconv.Quote(m.TableName) }

func (m *model) FilterArgs() string { return quoteAll(m.Filters) }

func quoteAll(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = strconv.Quote(s)
	}
	return strings.Join(q, ", ")
}

// UserFields are the fields the caller declared, not the standard ones.
func (m *model) UserFields() []Field {
	var out []Field
	for _, f := range m.Fields {
		if f.Sample != "" {
			out = append(out, f)
		}
	}
	return out
}

func (m *model) ModelImports() []string {
	var in []string
	for _, f := range m.Fields {
		switch {
		case strings.Contains(f.GoType, "time."):
			in = append(in, "time")
		case strings.Contains(f.GoType, "json."):
			in = append(in, "encoding/json")
		}
	}
	return uniq(in)
}

func (m *model) NeedsGorm() bool {
	for _, f := range m.Fields {
		if strings.Contains(f.GoType, "gorm.") {
			return true
		}
	}
	return false
}

func (m *model) FactoryImports() []string {
	var in []string
	for _, f := range m.UserFields() {
		for pkg, path := range map[string]string{"fmt.": "fmt", "seq.": "sync/atomic", "time.": "time", "json.": "encoding/json"} {
			if strings.Contains(f.Sample, pkg) {
				in = append(in, path)
			}
		}
	}
	return uniq(in)
}

func (m *model) NeedsSeq() bool { return m.factoryUses("seq.") }
func (m *model) NeedsPtr() bool { return m.factoryUses("ptr(") }

func (m *model) factoryUses(s string) bool {
	for _, f := range m.UserFields() {
		if strings.Contains(f.Sample, s) {
			return true
		}
	}
	return false
}

func uniq(ss []string) []string {
	slices.Sort(ss)
	return slices.Compact(ss)
}

// TestOptions is the argument list of crudtest.Run after valid.
func (m *model) TestOptions() string {
	if !m.Tenant {
		return ""
	}
	if m.TenantType == "string" {
		return `, crudtest.Tenants("a", "b")`
	}
	return fmt.Sprintf(", crudtest.Tenants(%[1]s(1), %[1]s(2))", m.TenantType)
}

// render produces the files of m, formatted, in generation order.
func render(dir string, m *model) ([]File, error) {
	names := []string{"model", "resource", "hooks", "factory", "api_test"}
	if len(m.Actions) > 0 {
		names = slices.Insert(names, 3, "actions")
	}
	var out []File
	for _, n := range names {
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, n+".go.tmpl", m); err != nil {
			return nil, fmt.Errorf("render %s: %w", n, err)
		}
		src, err := format.Source(buf.Bytes())
		if err != nil {
			return nil, fmt.Errorf("format %s: %w", n, err)
		}
		out = append(out, File{Path: path.Join(dir, m.Pkg, n+".go"), Content: string(src)})
	}
	return out, nil
}
