package crud

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/wordgate/qtoolkit/api"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Mount registers the endpoints. It panics on a declaration that cannot work,
// such as an unknown column. A resource can be mounted more than once.
func (r *Resource[T]) Mount(g gin.IRouter, path string, db *gorm.DB) {
	m := parse(r, db)
	for _, e := range []struct {
		op     Op
		method string
		path   string
		h      gin.HandlerFunc
	}{
		{List, http.MethodGet, path, m.list},
		{Create, http.MethodPost, path, m.create},
		{Get, http.MethodGet, path + "/:id", m.get},
	} {
		if slices.Contains(r.ops, e.op) {
			g.Handle(e.method, e.path, append(slices.Clone(r.use[e.op]), e.h)...)
		}
	}
}

// rows is the query every endpoint starts from. The scope's conditions become
// one group, so an Or in it cannot become an alternative to the id or a filter.
func (m *mounted[T]) rows(c *gin.Context, db *gorm.DB) *gorm.DB {
	q := db.WithContext(c.Request.Context()).Model(new(T))
	if m.scope == nil {
		return q
	}
	q = m.scope(c, q).Model(new(T))
	if cl, ok := q.Statement.Clauses["WHERE"]; ok {
		if where, ok := cl.Expression.(clause.Where); ok {
			cl.Expression = clause.Where{Exprs: []clause.Expression{clause.AndConditions{Exprs: where.Exprs}}}
			q.Statement.Clauses["WHERE"] = cl
		}
	}
	return q
}

// load reads the row of the request.
func (m *mounted[T]) load(c *gin.Context, db *gorm.DB) (*T, error) {
	id, err := m.equals(c.Request.Context(), m.pk, c.Param("id"))
	if err == nil {
		row := new(T)
		if err = m.rows(c, db).Where(id).Take(row).Error; err == nil {
			return row, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	return nil, api.NewError(http.StatusNotFound, "not found")
}

func (m *mounted[T]) list(c *gin.Context) {
	ctx, q, bad := c.Request.Context(), m.rows(c, m.db), map[string]string{}
	for _, col := range m.filters {
		f := m.schema.FieldsByDBName[col]
		if s, ok := c.GetQuery(jsonName(f)); ok {
			eq, err := m.equals(ctx, f, s)
			if err != nil {
				bad[jsonName(f)] = wrongType(f)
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
			names[i] = jsonName(m.schema.FieldsByDBName[c])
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

func (m *mounted[T]) create(c *gin.Context) {
	set, err := m.changes(c, Create)
	if err != nil {
		api.Fail(c, err)
		return
	}
	var out *T
	ctx := c.Request.Context()
	err = m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := new(T)
		if err := m.apply(ctx, tx, set, nil, row); err != nil {
			return err
		}
		if err := tx.Omit(clause.Associations).Create(row).Error; err != nil {
			return err
		}
		out, err = m.reload(ctx, tx, row)
		return err
	})
	m.answer(c, out, err)
}

// apply puts the client's values into row, then validates and calls the hook.
func (m *mounted[T]) apply(ctx context.Context, tx *gorm.DB, set []change, old, row *T) error {
	for _, s := range set {
		value(ctx, s.field, row).Set(s.value)
	}
	if err := m.defaults(ctx, row); err != nil {
		return err
	}
	if err := api.Validate(row); err != nil {
		return err
	}
	if m.before != nil {
		return m.before(ctx, tx, old, row)
	}
	return nil
}

// defaults does what GORM does on create, before validation, so that rules and
// hooks see the values that will be stored.
func (m *mounted[T]) defaults(ctx context.Context, row *T) error {
	for _, f := range m.schema.Fields {
		if f.DefaultValueInterface != nil && value(ctx, f, row).IsZero() {
			if err := f.Set(ctx, reflect.ValueOf(row).Elem(), f.DefaultValueInterface); err != nil {
				return err
			}
		}
	}
	return nil
}

// reload reads what the database stored. It ignores the scope: an action may
// move a row out of it.
func (m *mounted[T]) reload(ctx context.Context, tx *gorm.DB, row *T) (*T, error) {
	out := new(T)
	return out, tx.Where(m.same(ctx, m.pk, row)).Take(out).Error
}

func (m *mounted[T]) answer(c *gin.Context, data any, err error) {
	if err != nil {
		api.Fail(c, conflict(err))
		return
	}
	api.OK(c, data)
}

// conflict turns duplicate key and foreign key errors into a 409, whether or
// not the handle has TranslateError set.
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
	}
	return err
}
