package crud

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// mounted is a resource bound to a handle and its parsed schema.
type mounted[T any] struct {
	*Resource[T]
	db     *gorm.DB
	schema *schema.Schema
	pk     *schema.Field
	byJSON map[string]*schema.Field
}

func parse[T any](r *Resource[T], db *gorm.DB) *mounted[T] {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(new(T)); err != nil {
		panic(fmt.Sprintf("crud: %v", err))
	}
	m := &mounted[T]{Resource: r, db: db, schema: stmt.Schema, byJSON: map[string]*schema.Field{}}
	fail := func(format string, args ...any) {
		panic(fmt.Sprintf("crud: %s: ", m.schema.Name) + fmt.Sprintf(format, args...))
	}

	if len(m.schema.PrimaryFields) != 1 {
		fail("needs one primary key")
	}
	m.pk = m.schema.PrimaryFields[0]
	for _, f := range m.schema.Fields {
		name, tag := jsonName(f), f.Tag.Get("crud")
		m.byJSON[name] = f
		switch {
		case tag != "" && tag != "write" && tag != "create":
			fail("%s: unknown tag crud:%q", f.Name, tag)
		case tag != "" && f.DBName == "":
			fail("%s: writable without a column", f.Name)
		case tag != "" && name == "":
			fail("%s: writable without a JSON name", f.Name)
		case tag == "write" && f.PrimaryKey:
			fail("%s: a primary key cannot be updated", f.Name)
		}
		// GORM stores the default when it sees a zero value, so a plain int
		// with default 5 could never be set to 0.
		if d := f.DefaultValueInterface; d != nil && !reflect.ValueOf(d).IsZero() {
			if k := f.FieldType.Kind(); k != reflect.String && k != reflect.Pointer {
				fail("%s: default %v needs a pointer", f.Name, d)
			}
		}
	}
	delete(m.byJSON, "")

	for _, c := range slices.Concat(r.filters, r.search, r.sorts) {
		if m.schema.FieldsByDBName[c] == nil {
			fail("unknown column %q", c)
		}
	}
	for _, c := range r.filters {
		if jsonName(m.schema.FieldsByDBName[c]) == "" {
			fail("column %q has no JSON name to filter by", c)
		}
	}

	known := slices.Clone(allOps)
	for _, a := range r.actions {
		if slices.Contains(allOps, Op(a.name)) {
			fail("action %q has the name of an operation", a.name)
		}
		if slices.Contains(known, Op(a.name)) {
			fail("action %q declared twice", a.name)
		}
		known = append(known, Op(a.name))
	}
	for op := range r.use {
		if !slices.Contains(known, op) {
			fail("unknown operation %q", op)
		}
	}
	for _, op := range r.ops {
		if !slices.Contains(allOps, op) {
			fail("unknown operation %q", op)
		}
	}
	return m
}

// jsonName is the name encoding/json gives the field, or "" if it hides it.
func jsonName(f *schema.Field) string {
	switch name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name {
	case "":
		return f.Name
	case "-":
		return ""
	default:
		return name
	}
}

// value reads the Go value of a column from a row.
func value(ctx context.Context, f *schema.Field, row any) reflect.Value {
	return f.ReflectValueOf(ctx, reflect.ValueOf(row).Elem())
}

// equals parses s strictly, as a JSON body would be: "1abc", "0x1" or "yes" are
// errors, where GORM's own conversion returns some value.
func (m *mounted[T]) equals(ctx context.Context, f *schema.Field, s string) (clause.Expression, error) {
	v := reflect.New(f.FieldType)
	isString := f.IndirectFieldType.Kind() == reflect.String
	if isString || s == "null" || json.Unmarshal([]byte(s), v.Interface()) != nil {
		quoted, _ := json.Marshal(s)
		if err := json.Unmarshal(quoted, v.Interface()); err != nil {
			return nil, err
		}
	}
	row := new(T)
	value(ctx, f, row).Set(v.Elem())
	return m.matches(ctx, f, row), nil
}

// matches selects the rows that have row's value in column f.
func (m *mounted[T]) matches(ctx context.Context, f *schema.Field, row *T) clause.Expression {
	v, _ := f.ValueOf(ctx, reflect.ValueOf(row).Elem())
	return clause.Eq{Column: column(f.DBName), Value: v}
}

func column(name string) clause.Column {
	return clause.Column{Table: clause.CurrentTable, Name: name}
}

type change struct {
	field *schema.Field
	value reflect.Value
}

type body map[string]json.RawMessage

type request struct{ keys body }

func (r *request) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &r.keys) }

// changes reads the request body. It runs before any transaction starts, so a
// slow client never holds a row lock.
func (m *mounted[T]) changes(c *gin.Context, op Op) ([]change, error) {
	var req request
	if err := api.Bind(c, &req); err != nil {
		return nil, err
	}
	var set []change
	bad := map[string]string{}
	for name, raw := range req.keys {
		f := m.byJSON[name]
		if f == nil || !writable(f, op) {
			bad[name] = "not writable"
			continue
		}
		v := reflect.New(f.FieldType)
		if err := json.Unmarshal(raw, v.Interface()); err != nil {
			bad[name] = wrongType(f)
			continue
		}
		set = append(set, change{f, v.Elem()})
	}
	return set, invalid(bad)
}

func writable(f *schema.Field, op Op) bool {
	tag := f.Tag.Get("crud")
	return tag == "write" || tag == "create" && op == Create
}

func wrongType(f *schema.Field) string { return "must be " + f.IndirectFieldType.String() }

// invalid returns a 422 for the fields, or nil if there are none.
func invalid(fields map[string]string) error {
	if len(fields) == 0 {
		return nil
	}
	return &api.Error{Code: http.StatusUnprocessableEntity, Message: "invalid argument", Fields: fields}
}
