package tenant

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// The server tests conditions in the order it likes: with an index on title, the
// caller's condition on title comes before the one on tenant_id, on the rows of
// every tenant. So a condition consists of comparisons only, which cannot fail,
// wait or store anything. This is a list of what is allowed, not of what is not.
//
//	condition  = { NOT } ( comparison | "(" condition ")" ) [ ( AND | OR ) condition ]
//	comparison = TRUE | FALSE | NULL | EXISTS subquery
//	           | row [ NOT ] ( operator | LIKE | BETWEEN | IN ) ... | row IS [ NOT ] NULL
//	row        = value | "(" value { "," value } ")" | subquery
//	value      = column | parameter | TRUE | FALSE | NULL
//
// A column has to be one of the model: any other word can be a function, or a
// column of the statement around a subquery. In HAVING, where a name can be an
// expression of the SELECT list, it has to stand in an aggregate, which also
// keeps the server from moving the comparison to WHERE.
type grammar struct {
	tokens []word
	stmt   *gorm.Statement
	having bool
	write  bool
}

// condition checks the text of one condition.
func condition(stmt *gorm.Statement, tokens []word, having bool) error {
	if having && slices.ContainsFunc(tokens, func(t word) bool { return t.subquery }) {
		return errors.New("HAVING takes no subquery: read its values first")
	}
	p := &grammar{tokens: tokens, stmt: stmt, having: having, write: writes(stmt)}
	if err := p.condition(); err != nil {
		return err
	}
	if len(p.tokens) > 0 {
		return p.unexpected()
	}
	return nil
}

func (p *grammar) unexpected() error {
	at := "the end"
	if len(p.tokens) > 0 {
		at = p.tokens[0].text
	}
	where := "a condition compares columns of the model with parameters"
	if p.having {
		where = "HAVING compares COUNT, SUM, MIN, MAX or AVG of a column with parameters"
	}
	return fmt.Errorf("%s, not with functions, arithmetic or literals: at %q", where, at)
}

// accept skips the next tokens if they are these.
func (p *grammar) accept(words ...string) bool {
	if len(p.tokens) < len(words) {
		return false
	}
	for i, w := range words {
		if t := p.tokens[i]; t.quoted || !strings.EqualFold(t.text, w) {
			return false
		}
	}
	p.tokens = p.tokens[len(words):]
	return true
}

func (p *grammar) condition() error {
	for {
		for p.accept("NOT") {
		}
		// "(" starts a row or a condition.
		before := p.tokens
		if err := p.comparison(); err != nil {
			rest := p.tokens
			p.tokens = before
			if !p.accept("(") {
				p.tokens = rest
				return err
			}
			if inner := p.condition(); inner != nil {
				return inner
			}
			if !p.accept(")") {
				return p.unexpected()
			}
		}
		if !p.accept("AND") && !p.accept("OR") {
			return nil
		}
	}
}

func (p *grammar) comparison() error {
	if p.accept("EXISTS") {
		if !p.subquery() {
			return p.unexpected()
		}
		return nil
	}
	constant := len(p.tokens) > 0 && !p.tokens[0].quoted && constants[strings.ToUpper(p.tokens[0].text)]
	left, err := p.row()
	if err != nil {
		return err
	}
	rows := [][]value{left}
	next := func() bool {
		var r []value
		if r, err = p.row(); err == nil {
			rows = append(rows, r)
		}
		return err == nil
	}
	if p.accept("IS", "NULL") || p.accept("IS", "NOT", "NULL") {
		return nil
	}
	not := p.accept("NOT")
	switch {
	case !not && p.operator():
		next()
	case p.accept("LIKE"):
		if next() && p.accept("ESCAPE") {
			next()
		}
	case p.accept("BETWEEN"):
		if next() {
			if !p.accept("AND") {
				return p.unexpected()
			}
			next()
		}
	case p.accept("IN"):
		if p.subquery() {
			return nil
		}
		if !p.accept("(") {
			return p.unexpected()
		}
		for next() && p.accept(",") {
		}
		if err == nil && !p.accept(")") {
			return p.unexpected()
		}
	case !not && constant:
		return nil
	default:
		return p.unexpected()
	}
	if err == nil && p.write {
		err = convertible(rows)
	}
	return err
}

// subquery accepts one in its parentheses. They never get into a write, see scan.
func (p *grammar) subquery() bool {
	if len(p.tokens) < 3 || p.tokens[0].text != "(" || !p.tokens[1].subquery || p.tokens[2].text != ")" {
		return false
	}
	p.tokens = p.tokens[3:]
	return true
}

func (p *grammar) operator() bool {
	for _, op := range []string{"=", "<>", "!=", "<", ">", "<=", ">=", "<=>"} {
		if p.accept(op) {
			return true
		}
	}
	return false
}

var constants = map[string]bool{"TRUE": true, "FALSE": true, "NULL": true}

func (p *grammar) row() ([]value, error) {
	if !p.accept("(") {
		v, err := p.value()
		return []value{v}, err
	}
	var row []value
	for {
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		row = append(row, v)
		if p.accept(")") {
			return row, nil
		}
		if !p.accept(",") {
			return nil, p.unexpected()
		}
	}
}

// value is a column, or else a parameter or constant.
type value struct {
	column *schema.Field
	arg    any
}

func (p *grammar) value() (value, error) {
	if len(p.tokens) == 0 {
		return value{}, p.unexpected()
	}
	t := p.tokens[0]
	switch {
	case t.subquery: // as one value it fails with two rows, if the server gets there
		return value{}, errors.New("a subquery stands behind IN or EXISTS only: read a single value first")
	case t.text == "?":
		p.tokens = p.tokens[1:]
		return value{arg: t.arg}, nil
	case p.accept("NULL"):
		return value{}, nil
	case p.accept("TRUE"), p.accept("FALSE"):
		return value{arg: true}, nil
	case !p.having:
		f, err := p.column()
		return value{column: f}, err
	}
	for _, name := range []string{"COUNT", "SUM", "MIN", "MAX", "AVG"} {
		if !p.accept(name, "(") {
			continue
		}
		if name == "COUNT" && p.accept("*", ")") {
			return value{}, nil
		}
		p.accept("DISTINCT")
		if _, err := p.column(); err != nil {
			return value{}, err
		}
		if !p.accept(")") {
			return value{}, p.unexpected()
		}
		return value{}, nil
	}
	return value{}, p.unexpected()
}

// column takes a column of the model, with or without the name of its table.
func (p *grammar) column() (*schema.Field, error) {
	tokens, path := p.tokens, []string{}
	for {
		if len(tokens) == 0 || !tokens[0].name {
			return nil, p.unexpected()
		}
		path = append(path, tokens[0].text)
		tokens = tokens[1:]
		if len(tokens) == 0 || tokens[0].text != "." {
			break
		}
		tokens = tokens[1:]
	}
	name, table := path[len(path)-1], strings.Join(path[:len(path)-1], ".")
	own := p.stmt.Schema.Table
	if table == "" || table == own || strings.HasSuffix(own, "."+table) {
		for _, f := range p.stmt.Schema.Fields {
			if f.DBName != "" && strings.EqualFold(f.DBName, name) && (len(tokens) == 0 || tokens[0].text != "(") {
				p.tokens = tokens
				return f, nil
			}
		}
	}
	return nil, fmt.Errorf("%w; %s is no column of %s", p.unexpected(), strings.Join(path, "."), p.stmt.Schema.Name)
}

// convertible refuses comparisons of different types in UPDATE and DELETE. In
// strict mode a text that is no number or date fails the statement and is quoted
// in the error, and how far the server gets before that depends on all rows.
func convertible(rows [][]value) error {
	for i, row := range rows {
		for _, other := range rows[:i] {
			for j := range min(len(row), len(other)) {
				if !sameType(row[j], other[j]) || !sameType(other[j], row[j]) {
					return errors.New("UPDATE and DELETE compare a column only with values of its type")
				}
			}
		}
	}
	return nil
}

func sameType(a, b value) bool {
	if a.column == nil {
		return true // see the call with a and b swapped
	}
	kind := kindOf(a.column)
	if b.column != nil {
		return a.column == b.column || kind != "" && kind == kindOf(b.column)
	}
	if valuer, ok := b.arg.(driver.Valuer); ok && kind == "" && reflect.TypeOf(valuer) == a.column.FieldType {
		return true
	}
	arg, err := driver.DefaultParameterConverter.ConvertValue(b.arg)
	if err != nil { // an integer beyond int64
		return kind == "number" && reflect.ValueOf(b.arg).Kind() == reflect.Uint64
	}
	if raw, ok := arg.([]byte); ok {
		arg = string(raw)
	}
	switch arg := arg.(type) {
	case nil:
		return true
	case time.Time:
		return kind == "time"
	case string:
		return kind == "text" || kind == "number" && numeric.MatchString(arg) || kind == "time" && isTime(arg)
	default:
		return kind == "number"
	}
}

var (
	numeric  = regexp.MustCompile(`^ *[-+]?[0-9]+(\.[0-9]+)? *$`)
	typeName = regexp.MustCompile(`^[a-z]+`)
	kinds    = map[string]string{}
)

func init() {
	for kind, names := range map[string]string{
		"text":   "string bytes char varchar tinytext text mediumtext longtext binary varbinary tinyblob blob mediumblob longblob enum json",
		"number": "int uint float bool boolean tinyint smallint mediumint integer bigint serial decimal numeric double real",
		"time":   "time date datetime timestamp",
	} {
		for _, name := range strings.Fields(names) {
			kinds[name] = kind
		}
	}
}

// kindOf returns "text", "number" or "time", or "" for a type that the guard does
// not know. A type in the model's tag comes before the one of the Go field.
func kindOf(f *schema.Field) string {
	return kinds[typeName.FindString(strings.ToLower(string(f.DataType)))]
}

func isTime(s string) bool {
	for _, layout := range []string{time.DateOnly, time.DateTime} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}
