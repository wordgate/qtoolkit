// Package gen writes the files of a crud resource: model, resource, hooks,
// actions, factory and contract test. It never overwrites a file.
package gen

import (
	"fmt"
	"go/token"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Options say what to generate. Fields uses the grammar name:type[:rule,...];
// Table reads the columns from a database instead.
type Options struct {
	Name   string
	Fields []string
	Table  string
	// Writable are the columns of Table a client may write. Every other one is
	// read-only.
	Writable []string
	DSN      string
	Tenant   bool
	Actions  []string
	Dir      string
	DryRun   bool
}

// Field is one column of the model.
type Field struct {
	Name    string // Go name
	Column  string
	JSON    string
	GoType  string
	Gorm    []string // gorm tag entries after column:
	Binding []string
	Crud    string // "write", "create" or "" for read-only
	Filter  bool
	Comment string
	Sample  string // Go expression for the factory; "" for fields it leaves alone
	Unique  bool
	Hidden  bool // json:"-"
}

// Tag is the struct tag, in the order json, gorm, crud, binding.
func (f Field) Tag() string {
	json := f.JSON
	if f.Hidden {
		json = "-"
	}
	tag := fmt.Sprintf(`json:"%s" gorm:"%s"`, json, strings.Join(append([]string{"column:" + f.Column}, f.Gorm...), ";"))
	if f.Crud != "" {
		tag += fmt.Sprintf(` crud:"%s"`, f.Crud)
	}
	if len(f.Binding) > 0 {
		tag += fmt.Sprintf(` binding:"%s"`, strings.Join(f.Binding, ","))
	}
	return tag
}

var (
	argName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	// Values end up in struct tags, where `, " ; : and spaces mean something.
	safeValue = regexp.MustCompile(`^[A-Za-z0-9_.-]*$`)
)

var (
	fieldTypes = []string{"string", "text", "int", "int64", "bool", "time", "json"}
	rules      = []string{"required", "max", "min", "oneof", "default", "unique", "index", "filter", "create", "readonly"}
)

// reserved are the Go names the generator itself puts in the model.
var reserved = []string{"ID", "CreatedAt", "UpdatedAt", "DeletedAt", "TenantID", "TableName"}

func parseField(arg string) (*Field, error) {
	fail := func(format string, a ...any) (*Field, error) {
		return nil, fmt.Errorf("field %q: %s", arg, fmt.Sprintf(format, a...))
	}
	parts := strings.SplitN(arg, ":", 3)
	if len(parts) < 2 {
		return fail("want name:type[:rule,...]")
	}
	name, typ := parts[0], parts[1]
	if !argName.MatchString(name) {
		return fail("invalid name %q", name)
	}
	if token.IsKeyword(strings.ToLower(name)) {
		return fail("%q is a Go keyword", name)
	}
	if !slices.Contains(fieldTypes, typ) {
		return fail("unknown type %q (want %s)", typ, strings.Join(fieldTypes, " "))
	}

	r := map[string]string{}
	if len(parts) == 3 && parts[2] != "" {
		for _, item := range strings.Split(parts[2], ",") {
			k, v, hasValue := strings.Cut(item, "=")
			if !slices.Contains(rules, k) {
				return fail("unknown rule %q (want %s)", k, strings.Join(rules, " "))
			}
			if _, dup := r[k]; dup {
				return fail("rule %q given twice", k)
			}
			hasArg := slices.Contains([]string{"max", "min", "oneof", "default"}, k)
			if hasArg != hasValue {
				return fail("rule %q %s a value", k, map[bool]string{true: "needs", false: "takes no"}[hasArg])
			}
			r[k] = v
		}
	}
	_, create := r["create"]
	_, readonly := r["readonly"]
	if create && readonly {
		return fail("create and readonly exclude each other")
	}

	f := &Field{JSON: lowerFirst(words(name)), Column: snake(name), Name: pascal(name)}
	if f.JSON == "" || f.Column == "" {
		return fail("invalid name %q", name)
	}
	if slices.Contains(reserved, f.Name) {
		return fail("%q is reserved", name)
	}
	if !create && !readonly {
		f.Crud = "write"
	}
	if create {
		f.Crud = "create"
	}
	_, f.Filter = r["filter"]
	_, f.Unique = r["unique"]
	_, required := r["required"]

	isInt := typ == "int" || typ == "int64"
	isText := typ == "string" || typ == "text"
	for _, k := range []string{"max", "min"} {
		if _, ok := r[k]; ok && !isInt && !isText {
			return fail("rule %s does not apply to type %s", k, typ)
		}
	}
	if _, ok := r["oneof"]; ok && typ != "string" && !isInt {
		return fail("rule oneof does not apply to type %s", typ)
	}
	if (f.Unique || has(r, "index")) && (typ == "text" || typ == "json") {
		return fail("rule unique and index do not apply to type %s", typ)
	}
	if f.Filter && (typ == "text" || typ == "json") {
		return fail("rule filter does not apply to type %s", typ)
	}

	var hi, lo *int
	for k, dst := range map[string]**int{"max": &hi, "min": &lo} {
		if v, ok := r[k]; ok {
			n, err := strconv.Atoi(v)
			if err != nil || (isText && n < 0) {
				return fail("rule %s wants a number, got %q", k, v)
			}
			*dst = &n
		}
	}
	if hi != nil && typ == "string" && *hi > 4000 {
		return fail("max=%d is too long for a string column: use type text", *hi)
	}

	if max, ok := indexedSize(typ, hi); ok && (f.Unique || f.Filter || has(r, "index")) && max > 768 {
		return fail("a string of %d characters cannot be indexed: MariaDB allows 768 (utf8mb4)", max)
	}

	var oneof []string
	if v, ok := r["oneof"]; ok {
		oneof = strings.Split(v, "|")
		for _, o := range oneof {
			if o == "" || !safeValue.MatchString(o) || isInt && !isNumber(o) {
				return fail("rule oneof has the bad value %q", o)
			}
		}
	}

	// A non-zero default on a non-string column, and "required" on any column
	// that is not a string, need a pointer: a plain zero value cannot tell
	// "absent" from 0.
	def, hasDef := r["default"]
	pointer, nonZeroDefault := false, false
	if hasDef {
		if !safeValue.MatchString(def) {
			return fail("default %q may only hold letters, digits, _ . -", def)
		}
		switch typ {
		case "string":
		case "int", "int64":
			n, err := strconv.ParseInt(def, 10, 64)
			if err != nil {
				return fail("default %q is not a number", def)
			}
			nonZeroDefault = n != 0
		case "bool":
			if def != "true" && def != "false" {
				return fail("default %q is not true or false", def)
			}
			nonZeroDefault = def == "true"
		default:
			return fail("default does not apply to type %s", typ)
		}
		if oneof != nil && !slices.Contains(oneof, def) {
			return fail("default %q is not one of the oneof values", def)
		}
	}

	switch typ {
	case "string":
		f.GoType = "string"
		size := 255
		if hi != nil {
			size = max(*hi, 1)
		}
		f.Gorm = append(f.Gorm, "size:"+strconv.Itoa(size), "not null")
	case "text":
		f.GoType = "string"
		f.Gorm = append(f.Gorm, "type:text", "not null")
	case "int", "int64":
		f.GoType = typ
		f.Gorm = append(f.Gorm, "not null")
	case "bool":
		f.GoType = "bool"
		f.Gorm = append(f.Gorm, "not null")
	case "time":
		// A zero time is not a storable DATETIME, so time is always a pointer.
		f.GoType = "time.Time"
		pointer = true
		if required {
			f.Gorm = append(f.Gorm, "not null")
		}
	case "json":
		f.GoType = "json.RawMessage"
		f.Gorm = append(f.Gorm, "type:json")
		if required {
			f.Gorm = append(f.Gorm, "not null")
		}
	}
	if typ != "string" && typ != "text" && typ != "json" && (required || nonZeroDefault) {
		pointer = true
	}
	if pointer {
		f.GoType = "*" + f.GoType
	}
	if hasDef && def != "" {
		f.Gorm = append(f.Gorm, "default:"+def)
	}
	if f.Unique {
		f.Gorm = append(f.Gorm, "unique")
	}
	if has(r, "index") {
		f.Gorm = append(f.Gorm, "index")
	}

	switch {
	case required:
		f.Binding = append(f.Binding, "required")
	case typ == "string" && !hasDef && (hi != nil || lo != nil || oneof != nil):
		f.Binding = append(f.Binding, "omitempty")
	}
	if lo != nil {
		f.Binding = append(f.Binding, "min="+strconv.Itoa(*lo))
	}
	if hi != nil {
		f.Binding = append(f.Binding, "max="+strconv.Itoa(*hi))
	}
	if oneof != nil {
		f.Binding = append(f.Binding, "oneof="+strings.Join(oneof, " "))
	}

	// Left out, an int is 0, and 0 must pass the rules.
	if isInt && !required && !hasDef && !acceptsZero(lo, hi, oneof) {
		return fail("the field is 0 when the client sends nothing and 0 fails its rules: add required or default")
	}
	if isInt && hasDef && def == "0" && !acceptsZero(lo, hi, oneof) {
		return fail("the default 0 fails the rules: use required or default with a value that passes")
	}

	f.Sample = sample(typ, pointer, oneof, lo, hi, f.Unique)
	return f, nil
}

// indexedSize is the length of a string column, as MariaDB sees it.
func indexedSize(typ string, hi *int) (int, bool) {
	if typ != "string" {
		return 0, false
	}
	if hi != nil {
		return *hi, true
	}
	return 255, true
}

func acceptsZero(lo, hi *int, oneof []string) bool {
	if lo != nil && *lo > 0 || hi != nil && *hi < 0 {
		return false
	}
	return oneof == nil || slices.ContainsFunc(oneof, func(s string) bool { n, _ := strconv.Atoi(s); return n == 0 })
}

func has(r map[string]string, k string) bool { _, ok := r[k]; return ok }

func isNumber(s string) bool { _, err := strconv.ParseInt(s, 10, 64); return err == nil }

// sample is a Go expression for a valid value, for the factory.
func sample(typ string, pointer bool, oneof []string, min, max *int, unique bool) string {
	var e string
	switch typ {
	case "string", "text":
		s := "a"
		switch {
		case oneof != nil:
			s = oneof[0]
		case min != nil && *min > 1:
			s = strings.Repeat("a", *min)
		}
		if max != nil && len(s) > *max {
			s = s[:*max]
		}
		e = strconv.Quote(s)
		if unique && oneof == nil {
			if max != nil && *max < 8 { // no room for a prefix
				e = "fmt.Sprint(seq.Add(1))"
			} else {
				e = fmt.Sprintf(`fmt.Sprintf("%%s%%d", %s, seq.Add(1))`, e)
			}
		}
	case "int", "int64", "uint", "uint64":
		n := 1
		switch {
		case oneof != nil:
			n, _ = strconv.Atoi(oneof[0])
		case min != nil && *min > n:
			n = *min
		}
		if max != nil && n > *max {
			n = *max
		}
		e = strconv.Itoa(n)
		if unique && oneof == nil {
			e = fmt.Sprintf("%s(seq.Add(1))", typ)
		} else if typ != "int" {
			e = typ + "(" + e + ")"
		}
	case "bool":
		e = "true"
	case "time":
		e = "time.Now().UTC().Truncate(time.Second)"
	case "date": // a DATE column keeps no time of day
		e = "time.Now().UTC().Truncate(24 * time.Hour)"
	case "json":
		return "json.RawMessage(`{}`)"
	}
	if pointer {
		return "ptr(" + e + ")"
	}
	return e
}

// wordsOf splits a name at underscores and at lower-to-upper changes.
func wordsOf(s string) []string {
	var out []string
	var cur []rune
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case r == '_':
			if len(cur) > 0 {
				out = append(out, string(cur))
				cur = nil
			}
			continue
		case i > 0 && unicode.IsUpper(r) && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1])):
			out = append(out, string(cur))
			cur = nil
		}
		cur = append(cur, r)
	}
	if len(cur) > 0 {
		out = append(out, string(cur))
	}
	return out
}

func snake(s string) string {
	ws := wordsOf(s)
	for i := range ws {
		ws[i] = strings.ToLower(ws[i])
	}
	return strings.Join(ws, "_")
}

// words joins the words of s as camelCase words: openMode.
func words(s string) string {
	ws := wordsOf(s)
	for i := range ws {
		ws[i] = strings.ToLower(ws[i])
		if i > 0 {
			ws[i] = upperFirst(ws[i])
		}
	}
	return strings.Join(ws, "")
}

func pascal(s string) string {
	ws := wordsOf(s)
	for i, w := range ws {
		if strings.EqualFold(w, "id") {
			ws[i] = "ID"
		} else {
			ws[i] = upperFirst(strings.ToLower(w))
		}
	}
	return strings.Join(ws, "")
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}
