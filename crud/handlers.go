package crud

import (
	"errors"
	"fmt"
	"net/http"
	gopath "path"
	"reflect"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/crud/internal/field"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Mount registers the endpoints. It panics on a declaration that cannot work,
// such as an unknown column, and on a path that has an :id already. A resource
// can be mounted more than once.
func (r *Resource[T]) Mount(g gin.IRouter, path string, db *gorm.DB) {
	m := parse(r, db)
	full := path
	if b, ok := g.(interface{ BasePath() string }); ok {
		full = gopath.Join(b.BasePath(), path)
	}
	if slices.Contains(strings.Split(full, "/"), ":id") {
		panic(fmt.Sprintf("crud: %s: %s: :id is the row, name the parameter above it after its resource", m.schema.Name, full))
	}
	for _, e := range []struct {
		op     Op
		method string
		path   string
		h      gin.HandlerFunc
	}{
		{List, http.MethodGet, path, m.list},
		{Create, http.MethodPost, path, m.create},
		{Get, http.MethodGet, path + "/:id", m.get},
		{Update, http.MethodPatch, path + "/:id", m.update},
		{Delete, http.MethodDelete, path + "/:id", m.delete},
	} {
		if slices.Contains(r.ops, e.op) {
			g.Handle(e.method, e.path, append(slices.Clone(r.use[e.op]), e.h)...)
		}
	}
	for _, a := range r.actions {
		g.POST(path+"/:id/"+a.name, append(slices.Clone(r.use[Op(a.name)]), m.action(a))...)
	}
}

// rows is the query every endpoint starts from. The scope's conditions become
// one group, so an OR in it cannot become an alternative to the id or a filter.
func (m *mounted[T]) rows(c *gin.Context, db *gorm.DB) *gorm.DB {
	q := db.WithContext(c.Request.Context()).Model(new(T))
	if m.scope == nil {
		return q
	}
	q = m.scope(c, q).Model(new(T))
	// GORM runs functions passed to q.Scopes when the query executes, too late
	// for the group. The field is not exported; Len panics if it is renamed.
	if reflect.ValueOf(q.Statement).Elem().FieldByName("scopes").Len() > 0 {
		_ = q.AddError(errors.New("crud: Scope must add its conditions itself: call f(q) instead of q.Scopes(f)"))
	}
	if where, ok := q.Statement.Clauses["WHERE"]; ok {
		where.Expression = clause.Where{Exprs: []clause.Expression{group{where.Expression}}}
		q.Statement.Clauses["WHERE"] = where
	}
	return q
}

// group always writes parentheses. GORM decides by looking for " OR " in some
// expression types and misses named arguments, line breaks and "||".
type group struct{ clause.Expression }

func (g group) Build(b clause.Builder) {
	_ = b.WriteByte('(')
	g.Expression.Build(b)
	_ = b.WriteByte(')')
}

// load reads the row of the request.
func (m *mounted[T]) load(c *gin.Context, db *gorm.DB) (*T, error) {
	missing := api.NewError(http.StatusNotFound, "not found")
	id, broken := m.equals(c.Request.Context(), m.pk, c.Param("id"))
	if broken != "" {
		return nil, missing
	}
	row := new(T)
	err := m.rows(c, db).Where(id).Take(row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, missing
	}
	return row, err
}

func (m *mounted[T]) list(c *gin.Context) {
	ctx, q, bad := c.Request.Context(), m.rows(c, m.db), map[string]string{}
	for _, col := range m.filters {
		f := m.schema.FieldsByDBName[col]
		if s, ok := c.GetQuery(field.JSONName(f)); ok {
			eq, broken := m.equals(ctx, f, s)
			if broken != "" {
				bad[field.JSONName(f)] = broken
				continue
			}
			q = q.Where(eq)
		}
	}
	if s := c.Query("q"); s != "" && len(m.search) > 0 {
		q = q.Where(m.contains(s))
	}
	order, broken := m.order(c.Query("sort"))
	if broken != "" {
		bad["sort"] = broken
	}
	if err := invalid(bad); err != nil {
		api.Fail(c, err)
		return
	}

	p, items := api.PageFrom(c), []T{}
	q = q.Session(&gorm.Session{})
	if err := q.Count(&p.Total).Error; err != nil {
		api.Fail(c, err)
		return
	}
	if err := q.Clauses(order).Offset(p.Offset()).Limit(p.PageSize).Find(&items).Error; err != nil {
		api.Fail(c, err)
		return
	}
	api.List(c, items, p)
}

// contains is one parenthesised expression: clause.Or with a single column
// would be joined to the other conditions with OR.
func (m *mounted[T]) contains(s string) clause.Expression {
	const escape = "!"
	pattern := "%" + strings.NewReplacer(escape, escape+escape, "%", escape+"%", "_", escape+"_").Replace(s) + "%"
	var like []string
	var vars []any
	for _, col := range m.search {
		like = append(like, "? LIKE ? ESCAPE ?")
		vars = append(vars, column(col), pattern, escape)
	}
	return clause.Expr{SQL: "(" + strings.Join(like, " OR ") + ")", Vars: vars}
}

// order sorts by the JSON name in s, or by the default, with the primary key
// as tie-breaker so that pages do not overlap. The string is the broken rule.
func (m *mounted[T]) order(s string) (clause.OrderBy, string) {
	col, desc := strings.CutPrefix(m.defSort, "-")
	if s != "" {
		var name string
		name, desc = strings.CutPrefix(s, "-")
		names := make([]string, len(m.sorts))
		for i, c := range m.sorts {
			names[i] = field.JSONName(m.schema.FieldsByDBName[c])
		}
		i := slices.Index(names, name)
		if i < 0 {
			return clause.OrderBy{}, "oneof=" + strings.Join(names, " ")
		}
		col = m.sorts[i]
	}
	by := clause.OrderBy{}
	for _, name := range []string{col, m.pk.DBName} {
		if name != "" {
			by.Columns = append(by.Columns, clause.OrderByColumn{Column: column(name), Desc: desc})
		}
	}
	return by, ""
}

func (m *mounted[T]) get(c *gin.Context) {
	row, err := m.load(c, m.db)
	m.answer(c, row, err)
}

func (m *mounted[T]) answer(c *gin.Context, data any, err error) {
	if err != nil {
		api.Fail(c, conflict(err))
		return
	}
	api.OK(c, data)
}

// conflict turns duplicate key and foreign key errors into a 409, whether or
// not the handle has TranslateError set, and so error 1020: the transaction
// locks a row that has changed since its first read (MariaDB 11.8).
func conflict(err error) error {
	var number uint16
	if e := (*mysql.MySQLError)(nil); errors.As(err, &e) {
		number = e.Number
	}
	switch {
	case number == 1062 || errors.Is(err, gorm.ErrDuplicatedKey):
		return api.NewError(http.StatusConflict, "already exists")
	case number == 1451 || number == 1452 || errors.Is(err, gorm.ErrForeignKeyViolated):
		return api.NewError(http.StatusConflict, "conflicts with a related row")
	case number == 1020:
		return api.NewError(http.StatusConflict, "just changed by someone else: reload and try again")
	}
	return err
}
