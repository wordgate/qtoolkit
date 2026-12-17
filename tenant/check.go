package tenant

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// Reading another table inside an expression takes the word SELECT. The guard
// marks both ends of each subquery it builds; a SELECT without the marks comes
// from raw SQL or from another handle. The marks cannot be guessed and differ per
// process, guard and tenant.
var (
	secret  = rand.Text()
	endMark = "/*end:" + secret[:8] + "*/"
)

func mark(stmt *gorm.Statement) string {
	whose := "nobody"
	if id, ok := From(stmt.Context); ok {
		name, _ := text(id)
		whose = "tenant " + name
	}
	// Each guard has a dialector of its own. Another one may know another database.
	return fmt.Sprintf("/*tenant:%.8x*/", sha256.Sum256(fmt.Appendf(nil, "%s %p %s", secret, stmt.DB.Dialector, whose)))
}

// writes reports whether the statement changes rows.
func writes(stmt *gorm.Statement) bool { return stmt.BuildClauses[0] != "SELECT" }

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
		prefix := "SELECT "
		if stmt.DB.DryRun { // may become a subquery
			c.AfterNameExpression = clause.Expr{SQL: mark(stmt)}
			prefix += mark(stmt) + " "
		}
		return whole(stmt, prefix, "FROM", func() { next(c, stmt) })
	case "FROM": // no joins: the condition covers one table
		return exactly(stmt, "FROM "+table, func() { next(c, stmt) })
	case "INSERT":
		return exactly(stmt, "INSERT INTO "+table, func() { next(c, stmt) })
	case "UPDATE":
		return exactly(stmt, "UPDATE "+table, func() { next(c, stmt) })
	case "DELETE":
		return exactly(stmt, "DELETE", func() { next(c, stmt) })
	case "WHERE":
		return buildWhere(c, stmt, f)
	case "GROUP BY":
		return buildGroup(c, stmt, next)
	case "ORDER BY":
		tokens, err := scan(stmt, "ORDER BY ", "", func() { next(c, stmt) })
		return errors.Join(err, noClause(tokens))
	case "LIMIT", "FOR":
		start := stmt.SQL.Len()
		err := whole(stmt, "", "", func() { next(c, stmt) })
		if got := stmt.SQL.String()[start:]; err == nil && !tail.MatchString(got) {
			err = fmt.Errorf("unexpected %q", got)
		}
		return err
	}
	if f != nil {
		switch name {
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

var tail = regexp.MustCompile(`^(LIMIT \?( OFFSET \?)?|OFFSET \?|FOR UPDATE( NOWAIT| SKIP LOCKED)?|FOR SHARE( NOWAIT| SKIP LOCKED)?|LOCK IN SHARE MODE)$`)

// buildWhere puts the caller's conditions, all of them in one pair of
// parentheses, behind the tenant's. f is nil for a model without a tenant.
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

	exprs, err := conditions(stmt, where.Exprs, false)
	if err != nil {
		return err
	}
	where.Exprs = exprs
	if f == nil {
		if len(where.Exprs) > 0 {
			stmt.WriteString("WHERE ")
			where.Build(stmt)
		}
		return nil
	}

	// gorm refuses to update or delete all rows, but now there always is a
	// condition: do here what its checkMissingWhereConditions does.
	given := len(where.Exprs)
	if _, ok := stmt.Clauses["soft_delete_enabled"]; ok {
		given--
	}
	if given < 1 && !stmt.AllowGlobalUpdate && writes(stmt) {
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
	stmt.WriteString(" AND (")
	where.Build(stmt)
	return stmt.WriteByte(')')
}

// conditions checks each condition by itself and returns them as groups. "TRUE) OR
// (TRUE" is balanced inside the parentheses that gorm puts around it, and gorm puts
// none around an OR between tabs. Both would cancel the conditions next to it, such
// as the one on deleted_at.
func conditions(stmt *gorm.Statement, exprs []clause.Expression, having bool) ([]clause.Expression, error) {
	groups := make([]clause.Expression, len(exprs)) // exprs can belong to a query that is used again
	for i, e := range exprs {
		var err error
		switch e := e.(type) {
		case clause.AndConditions:
			e.Exprs, err = conditions(stmt, e.Exprs, having)
			groups[i] = e
		case clause.OrConditions:
			e.Exprs, err = conditions(stmt, e.Exprs, having)
			groups[i] = e
		case clause.NotConditions:
			e.Exprs, err = conditions(stmt, e.Exprs, having)
			groups[i] = e
		default:
			alone := scratch(stmt)
			var tokens []word
			if tokens, err = scan(alone, "", "", func() { e.Build(alone) }); err == nil {
				err = condition(alone, tokens, having)
			}
			groups[i] = e
			if joined(tokens) {
				groups[i] = group{e}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return groups, nil
}

// joined reports whether an AND or OR stands outside parentheses.
func joined(tokens []word) bool {
	depth := 0
	for _, t := range tokens {
		switch strings.ToUpper(t.text) {
		case "(":
			depth++
		case ")":
			depth--
		case "AND", "OR":
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

type group struct{ clause.Expression }

func (g group) Build(b clause.Builder) {
	b.WriteByte('(')
	g.Expression.Build(b)
	b.WriteByte(')')
}

func scratch(stmt *gorm.Statement) *gorm.Statement {
	return &gorm.Statement{DB: stmt.DB, Table: stmt.Table, Schema: stmt.Schema, Context: stmt.Context, Clauses: map[string]clause.Clause{}, BuildClauses: stmt.BuildClauses}
}

// buildGroup checks the columns and the conditions of HAVING apart from each other.
func buildGroup(c clause.Clause, stmt *gorm.Statement, next clause.ClauseBuilder) error {
	by, ok := c.Expression.(clause.GroupBy)
	if !ok || c.Builder != nil || c.BeforeExpression != nil || c.AfterNameExpression != nil || c.AfterExpression != nil {
		return errors.New("only columns and conditions are allowed")
	}
	having, err := conditions(stmt, by.Having, true)
	if err != nil {
		return err
	}
	by.Having = having
	c.Expression = by
	alone := scratch(stmt)
	tokens, err := scan(alone, "", "", func() { clause.GroupBy{Columns: by.Columns}.Build(alone) })
	if err := errors.Join(err, noClause(tokens)); err != nil {
		return err
	}
	next(c, stmt)
	return nil
}

// noClause refuses a clause that a fragment adds behind its expression, such as
// LIMIT ROWS EXAMINED, which counts the rows of every tenant. A word that follows
// a value has to be an operator. The words that start a clause are refused
// everywhere, because an operator can also be the name of a column.
func noClause(tokens []word) error {
	depth, value := 0, false // whether a value has just ended
	for _, t := range tokens {
		upper := strings.ToUpper(t.text)
		switch {
		case t.text == "(":
			depth++
			value = false
		case t.text == ")":
			depth--
			value = true
		case depth > 0:
		case t.name && clauses[upper]:
			return fmt.Errorf("%s is not allowed here, quote it if it is a column", upper)
		case t.name && operators[upper]:
			value = false
		case t.name && value && !endings[upper]:
			return fmt.Errorf("%s is not allowed behind a value", upper)
		default:
			value = t.name || t.number || t.text == "?"
		}
	}
	return nil
}

var (
	operators = set("AND OR XOR NOT IS IN LIKE ESCAPE BETWEEN REGEXP RLIKE DIV MOD COLLATE CASE WHEN THEN ELSE OVER")
	endings   = set("ASC DESC END")
	clauses   = set("HAVING WINDOW WITH ORDER LIMIT OFFSET FETCH PROCEDURE INTO FOR LOCK UNION EXCEPT INTERSECT RETURNING")
)

func set(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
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

// whole runs build and checks the text it writes after prefix, see scan.
func whole(stmt *gorm.Statement, prefix, not string, build func()) error {
	_, err := scan(stmt, prefix, not, build)
	return err
}

type word struct {
	text     string // an identifier keeps its backticks, so that `(` is no parenthesis
	arg      any    // the parameter of "?"
	name     bool   // a word or an identifier
	number   bool
	subquery bool
}

// scan runs build and checks that the text it writes after prefix means the same
// wherever it stands: parentheses and backticks are closed, each parameter has its
// placeholder, and nothing in it ends the statement, hides a part of it or reads a
// table. not is "FROM" or ",", which may then only stand in parentheses.
func scan(stmt *gorm.Statement, prefix, not string, build func()) ([]word, error) {
	start, vars := stmt.SQL.Len(), len(stmt.Vars)
	build()
	sql, ok := strings.CutPrefix(stmt.SQL.String()[start:], prefix)
	if !ok {
		return nil, errors.New("unexpected start")
	}
	for i := range len(sql) {
		if sql[i] >= 0x80 { // a space or half a character, depending on the connection
			return nil, errors.New("only ASCII is allowed, pass values as parameters")
		}
		// The driver may put a number in place of ?, and "?.e1HAVING" is two words.
		if sql[i] == '?' && i+1 < len(sql) && (sql[i+1] == '.' || letter(sql[i+1])) {
			return nil, errors.New("a placeholder needs a space behind it")
		}
	}
	args := stmt.Vars[vars:]
	if n := strings.Count(sql, "?"); n != len(args) {
		return nil, fmt.Errorf("%d placeholders for %d parameters", n, len(args))
	}
	var tokens []word
	depth := 0
	for len(sql) > 0 {
		c, t := sql[0], word{}
		switch {
		case c == ' ', c == '\t', c == '\n', c == '\r':
			sql = sql[1:]
			continue
		case c == '`':
			n := strings.IndexByte(sql[1:], '`')
			if n < 1 || strings.HasPrefix(sql[n+2:], "`") || strings.Contains(sql[:n+1], "?") {
				return nil, errors.New("malformed identifier")
			}
			tokens = append(tokens, word{text: sql[:n+2], name: true})
			sql = sql[n+2:]
			continue
		case c == '\'', c == '"', c == ';', c == '#', strings.HasPrefix(sql, "--"), strings.HasPrefix(sql, "/*"):
			return nil, errors.New("literals, comments and semicolons are not allowed, pass values as parameters")
		case '0' <= c && c <= '9': // "1.e1FROM" is a number and a word
			t = word{text: number.FindString(sql), number: true}
		case letter(c):
			n := 1
			for n < len(sql) && letter(sql[n]) {
				n++
			}
			t = word{text: sql[:n], name: true}
		default:
			if t = (word{text: operator.FindString(sql)}); t.text == "" { // such as \v, a space, and \N, which is NULL, also in \NHAVING
				return nil, fmt.Errorf("%q is not allowed", c)
			}
		}
		sql = sql[len(t.text):]
		switch upper := strings.ToUpper(t.text); {
		case upper == "(":
			depth++
		case upper == ")":
			if depth--; depth < 0 {
				return nil, errors.New("unbalanced parentheses")
			}
		case upper == "?":
			t.arg, args = args[0], args[1:]
		case upper == "SELECT":
			body, rest, err := subquery(stmt, sql)
			if err != nil {
				return nil, err
			}
			if len(tokens) == 0 || tokens[len(tokens)-1].text != "(" || !strings.HasPrefix(strings.TrimSpace(rest), ")") {
				return nil, errors.New("a subquery needs its own parentheses")
			}
			t.subquery, t.name, sql, args = true, false, rest, args[strings.Count(body, "?"):]
		case upper == "TABLE", upper == not && depth == 0:
			return nil, fmt.Errorf("%s is not allowed here", upper)
		}
		tokens = append(tokens, t)
	}
	if depth != 0 {
		return nil, errors.New("unbalanced parentheses")
	}
	return tokens, nil
}

// subquery cuts the rest of a subquery off sql, which continues behind its SELECT.
// The guard has checked all of it when it was built, except for where it would
// stand: IN compares its columns with the rows of every tenant, so these have to
// be plain, and in a write its comparisons can fail, see convertible.
func subquery(stmt *gorm.Statement, sql string) (body, rest string, err error) {
	own := " " + mark(stmt) + " "
	body, ok := strings.CutPrefix(sql, own)
	if !ok {
		return "", "", errors.New("a SELECT that the guard did not build for this tenant")
	}
	if writes(stmt) {
		return "", "", errors.New("INSERT, UPDATE and DELETE take no subquery: read the values first, in the same transaction if it matters")
	}
	if !plainColumns.MatchString(body) {
		return "", "", errors.New("a subquery selects columns, or COUNT, SUM, MIN, MAX or AVG of one")
	}
	end := 0
	for depth := 1; depth > 0; {
		n := strings.Index(body[end:], endMark)
		if n < 0 {
			return "", "", errors.New("a subquery without its end")
		}
		depth += strings.Count(body[end:end+n], own) - 1
		end += n + len(endMark)
	}
	return body[:end], body[end:], nil
}

var (
	number       = regexp.MustCompile(`^[0-9]+(\.[0-9]*)?([eE][-+]?[0-9]+)?`)
	operator     = regexp.MustCompile(`^(<=>|<=|>=|<>|!=|[-+*/%&|^~!=<>(),.?:@])`)
	plainColumns = func() *regexp.Regexp {
		const name = "(`[^`]+`|[A-Za-z0-9_$]+)"
		const column = name + `(\.` + name + `)*`
		const item = `(\*|` + column + `|(?i:COUNT|SUM|MIN|MAX|AVG)\((\*|((?i:DISTINCT) )?` + column + `)\))`
		return regexp.MustCompile(`^((?i:DISTINCT) )?` + item + `( *, *` + item + `)* FROM `)
	}()
)

func letter(c byte) bool {
	return c == '_' || c == '$' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}
