package tenant

import (
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// Reading another table inside an expression takes the word SELECT. The guard
// marks both ends of each SELECT it builds; one without the marks comes from raw
// SQL or from another handle. The marks cannot be guessed: they differ in each
// process.
var (
	mark    = "/*tenant:" + rand.Text()[:8] + "*/"
	endMark = "/*end:" + rand.Text()[:8] + "*/"
)

// checked wraps the builder of one clause. gorm renders each clause on its own,
// from conditions, columns and values that may all contain raw SQL, so the guard
// looks at the rendered text: a clause that is whole cannot change the meaning
// of the next one.
func checked(name string, next clause.ClauseBuilder) clause.ClauseBuilder {
	if next == nil {
		next = func(c clause.Clause, b clause.Builder) { c.Build(b) }
	}
	return func(c clause.Clause, b clause.Builder) {
		stmt, ok := b.(*gorm.Statement)
		if !ok || bypassed(stmt.Context) {
			next(c, b)
			return
		}
		if stmt.Error != nil { // gorm goes on building, but will not run it
			return
		}
		if err := build(name, c, stmt, next); err != nil {
			_ = stmt.AddError(fmt.Errorf("%w: %s: %w", ErrUnsafe, name, err))
		}
	}
}

func build(name string, c clause.Clause, stmt *gorm.Statement, next clause.ClauseBuilder) error {
	f := column(stmt.Schema)
	table := stmt.Quote(stmt.Schema.Table)
	switch name {
	case "SELECT":
		c.AfterNameExpression = clause.Expr{SQL: mark}
		return whole(stmt, "SELECT "+mark+" ", "FROM", func() { next(c, stmt) })
	case "FROM": // no joins: the condition covers one table
		return exactly(stmt, "FROM "+table, func() { next(c, stmt) })
	case "INSERT":
		return exactly(stmt, "INSERT INTO "+table, func() { next(c, stmt) })
	case "UPDATE":
		return exactly(stmt, "UPDATE "+table, func() { next(c, stmt) })
	case "DELETE":
		return exactly(stmt, "DELETE", func() { next(c, stmt) })
	}
	if f != nil {
		switch name {
		case "WHERE":
			return buildWhere(c, stmt, f)
		case "VALUES":
			return buildValues(c, stmt, f)
		case "SET":
			return buildSet(c, stmt, f)
		case "ON CONFLICT":
			// The driver ignores DoNothing if there is something to update.
			oc, ok := c.Expression.(clause.OnConflict)
			if !ok || !oc.DoNothing || oc.UpdateAll || len(oc.DoUpdates) > 0 {
				return errors.New("an upsert can overwrite the row of another tenant, only DoNothing cannot")
			}
			// RETURNING would answer with the row in the way, whoever owns it.
			delete(stmt.Clauses, "RETURNING")
		}
	}
	return whole(stmt, "", "", func() { next(c, stmt) })
}

// buildWhere puts the caller's conditions, all of them in one pair of
// parentheses, behind the tenant's.
func buildWhere(c clause.Clause, stmt *gorm.Statement, f *schema.Field) error {
	var where clause.Where
	if c.Expression != nil {
		var ok bool
		if where, ok = c.Expression.(clause.Where); !ok {
			return fmt.Errorf("unknown condition %T", c.Expression)
		}
	}
	if c.Builder != nil || c.BeforeExpression != nil || c.AfterNameExpression != nil || c.AfterExpression != nil {
		return errors.New("only conditions are allowed")
	}

	// gorm refuses to update or delete all rows, but now there always is a
	// condition: do here what its checkMissingWhereConditions does.
	conditions := len(where.Exprs)
	if _, ok := stmt.Clauses["soft_delete_enabled"]; ok {
		conditions--
	}
	if conditions < 1 && !stmt.AllowGlobalUpdate && !strings.HasPrefix(stmt.SQL.String(), "SELECT") {
		_ = stmt.AddError(gorm.ErrMissingWhereClause)
		return nil
	}

	id, err := tenantOf(stmt, f)
	if err != nil {
		return err
	}
	col := clause.Column{Table: clause.CurrentTable, Name: f.DBName}
	stmt.WriteString("WHERE ")
	stmt.WriteQuoted(col)
	stmt.WriteString(" = ")
	stmt.AddVar(stmt, id)
	if _, isText := text(id); isText {
		// The usual collations ignore case, accents and trailing spaces. The
		// comparison above still finds the rows by index.
		stmt.WriteString(" AND BINARY ")
		stmt.WriteQuoted(col)
		stmt.WriteString(" = ")
		stmt.AddVar(stmt, id)
	}
	if len(where.Exprs) == 0 {
		return nil
	}
	if err := wholeEach(stmt, where.Exprs); err != nil {
		return err
	}
	stmt.WriteString(" AND (")
	defer stmt.WriteByte(')')
	return whole(stmt, "", "", func() { where.Build(stmt) })
}

// wholeEach checks each condition by itself. "1=1) OR (1=1" is balanced inside
// the parentheses that gorm puts around it, and would cancel the conditions next
// to it, such as the one on deleted_at.
func wholeEach(stmt *gorm.Statement, exprs []clause.Expression) error {
	for _, e := range exprs {
		var inner []clause.Expression
		switch e := e.(type) {
		case clause.AndConditions:
			inner = e.Exprs
		case clause.OrConditions:
			inner = e.Exprs
		case clause.NotConditions:
			inner = e.Exprs
		default:
			alone := &gorm.Statement{DB: stmt.DB, Table: stmt.Table, Schema: stmt.Schema, Context: stmt.Context, Clauses: map[string]clause.Clause{}}
			if err := whole(alone, "", "", func() { e.Build(alone) }); err != nil {
				return err
			}
		}
		if err := wholeEach(stmt, inner); err != nil {
			return err
		}
	}
	return nil
}

// buildValues writes the tenant into each row, and checks each value by itself:
// inside the parentheses of a row, "1), (2" is balanced.
func buildValues(c clause.Clause, stmt *gorm.Statement, f *schema.Field) error {
	values, ok := c.Expression.(clause.Values)
	id, err := tenantOf(stmt, f)
	if !ok || err != nil {
		return errors.Join(err, fmt.Errorf("values %T", c.Expression))
	}
	at := len(values.Columns)
	for i, col := range values.Columns {
		if col.Name == f.DBName {
			at = i
		}
	}
	if at == len(values.Columns) {
		values.Columns = append(values.Columns, clause.Column{Name: f.DBName})
	}
	stmt.WriteQuoted(values.Columns)
	stmt.WriteString(" VALUES ")
	for i, row := range values.Values {
		if i > 0 {
			stmt.WriteByte(',')
		}
		stmt.WriteByte('(')
		for j := range values.Columns {
			if j > 0 {
				stmt.WriteByte(',')
			}
			if j == at {
				stmt.AddVar(stmt, id)
			} else if err := whole(stmt, "", ",", func() { stmt.AddVar(stmt, row[j]) }); err != nil {
				return err
			}
		}
		stmt.WriteByte(')')
	}
	return nil
}

// buildSet allows the columns of the model, except the tenant's.
func buildSet(c clause.Clause, stmt *gorm.Statement, f *schema.Field) error {
	set, ok := c.Expression.(clause.Set)
	if !ok {
		return fmt.Errorf("unknown assignment %T", c.Expression)
	}
	stmt.WriteString("SET ")
	for i, a := range set {
		if stmt.Schema.FieldsByDBName[a.Column.Name] == nil || a.Column.Name == f.DBName || a.Column.Raw {
			return fmt.Errorf("column %q", a.Column.Name)
		}
		if i > 0 {
			stmt.WriteByte(',')
		}
		stmt.WriteQuoted(clause.Column{Name: a.Column.Name})
		stmt.WriteByte('=')
		if err := whole(stmt, "", ",", func() { stmt.AddVar(stmt, a.Value) }); err != nil {
			return err
		}
	}
	return nil
}

// exactly runs build and wants just this text from it.
func exactly(stmt *gorm.Statement, want string, build func()) error {
	start, vars := stmt.SQL.Len(), len(stmt.Vars)
	build()
	if got := stmt.SQL.String()[start:]; got != want || len(stmt.Vars) != vars {
		return fmt.Errorf("%q instead of %q", got, want)
	}
	return nil
}

// whole runs build and checks that the text it writes after prefix means the
// same wherever it stands: parentheses and backticks are closed, each parameter
// has its placeholder, and nothing in it ends the statement, hides a part of it
// or reads a table. not is "FROM" or ",", which may then only stand in
// parentheses.
func whole(stmt *gorm.Statement, prefix, not string, build func()) error {
	start, vars := stmt.SQL.Len(), len(stmt.Vars)
	build()
	sql, ok := strings.CutPrefix(stmt.SQL.String()[start:], prefix)
	if !ok {
		return errors.New("unexpected start")
	}
	for i := range len(sql) {
		if sql[i] >= 0x80 { // a space or half a character, depending on the connection
			return errors.New("only ASCII is allowed, pass values as parameters")
		}
	}
	depth, placeholders := 0, 0
	before := byte(0) // the last byte that is not a space
	for i := 0; i < len(sql); i++ {
		c, rest := sql[i], sql[i:]
		switch {
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth < 0 {
				return errors.New("unbalanced parentheses")
			}
		case c == '?':
			placeholders++
		case c == ',' && depth == 0 && not == ",":
			return errors.New("more than one value")
		case c == '`':
			n := strings.IndexByte(rest[1:], '`')
			if n < 1 || strings.HasPrefix(rest[n+2:], "`") || strings.Contains(rest[:n+1], "?") {
				return errors.New("malformed identifier")
			}
			i += n + 1
		case strings.HasPrefix(rest, endMark):
			if !strings.HasPrefix(strings.TrimSpace(rest[len(endMark):]), ")") {
				return errors.New("a subquery needs its own parentheses")
			}
			i += len(endMark) - 1
		case c == '\'', c == '"', c == ';', c == '#', strings.HasPrefix(rest, "--"), strings.HasPrefix(rest, "/*"):
			return errors.New("literals, comments and semicolons are not allowed, pass values as parameters")
		case '0' <= c && c <= '9': // "1e1FROM" is a number and a word
			i += len(number.FindString(rest)) - 1
		case letter(c):
			n := 1
			for n < len(rest) && letter(rest[n]) {
				n++
			}
			switch word := strings.ToUpper(rest[:n]); {
			case word == "SELECT":
				if before != '(' || !strings.HasPrefix(rest[n:], " "+mark) {
					return errors.New("a SELECT that the guard did not build")
				}
				n += 1 + len(mark)
			case word == "TABLE", word == not && depth == 0:
				return fmt.Errorf("%s is not allowed", word)
			}
			i += n - 1
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			before = c
		}
	}
	if depth != 0 {
		return errors.New("unbalanced parentheses")
	}
	if placeholders != len(stmt.Vars)-vars {
		return fmt.Errorf("%d placeholders for %d parameters", placeholders, len(stmt.Vars)-vars)
	}
	return nil
}

var number = regexp.MustCompile(`^[0-9]+([eE][0-9]+)?`)

func letter(c byte) bool {
	return c == '_' || c == '$' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}
