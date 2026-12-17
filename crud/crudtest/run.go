package crudtest

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"

	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/internal/field"
	"github.com/wordgate/qtoolkit/tenant"
)

// Option adjusts Run.
type Option func(*options)

type options struct {
	before  []gin.HandlerFunc
	tenants []any // two or none
	noIndex []string
	rows    func() []any
}

// With runs handlers before the endpoints, for example to sign in the user that
// Use or Scope read.
func With(h ...gin.HandlerFunc) Option {
	return func(o *options) { o.before = append(o.before, h...) }
}

// Tenants checks that tenant a cannot reach the rows of tenant b. The whole
// contract runs on a handle from tenant.Guard, with a bound to each request
// after the handlers of With. It also runs tenant.Lint on the test's module.
func Tenants(a, b any) Option {
	return func(o *options) { o.tenants = []any{a, b} }
}

// NoIndex accepts that the list filters or sorts by these columns without an
// index, for a table that stays small.
func NoIndex(columns ...string) Option {
	return func(o *options) { o.noIndex = append(o.noIndex, columns...) }
}

// Rows stores the rows that valid belongs to before each test, for tenant a with
// Tenants. f returns pointers to new values of other models than T each time, with
// the ids that valid uses: &Course{ID: 1}.
func Rows(f func() []any) Option { return func(o *options) { o.rows = f } }

// Run checks that the endpoints of r do what its declaration says. The subtests
// are derived from the operations, filters, and `crud` and `binding` tags; what
// cannot be derived is logged as "not covered". Business rules and actions need
// tests of their own. Each column that a list sorts or filters by needs an index,
// which starts with tenant_id if the table has one; see NoIndex.
//
// valid returns a row that the rules and BeforeSave accept as it is, inside the
// Scope if there is one. Unique columns must differ between calls. Tables that
// hooks use besides T's must exist: call DB(t, &Other{}) before Run.
func Run[T any](t *testing.T, r *crud.Resource[T], valid func() T, opts ...Option) {
	parsed, err := schema.Parse(new(T), &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	c := &contract[T]{resource: r, valid: valid, spec: r.Spec(), schema: parsed, pk: parsed.PrioritizedPrimaryField}
	for _, o := range opts {
		o(&c.options)
	}
	if c.has(crud.Create) {
		t.Run("create", c.create)
	}
	if c.has(crud.Get) {
		t.Run("get", c.get)
		t.Run("get/404", c.getMissing)
	}
	if c.has(crud.List) {
		t.Run("list/page", c.page)
		t.Run("index", c.indexes)
		for _, col := range c.spec.Filters {
			t.Run("filter/"+col, func(t *testing.T) { c.filter(t, parsed.FieldsByDBName[col]) })
		}
	}
	if c.has(crud.Delete) {
		t.Run("delete", c.delete)
	}
	belongs := map[*schema.Field]bool{}
	for _, rel := range parsed.Relationships.BelongsTo {
		f := rel.References[0].ForeignKey
		if belongs[f] = true; writable(f, crud.Create) {
			t.Run("parent/"+field.JSONName(f), func(t *testing.T) { c.parent(t, f, rel.FieldSchema) })
		}
	}
	for _, f := range parsed.Fields {
		name := field.JSONName(f)
		if name == "" {
			continue
		}
		if strings.HasSuffix(f.DBName, "_id") && writable(f, crud.Create) && !belongs[f] {
			t.Logf("not covered: %s: the model has no relation for it, so nothing checks that the row exists", f.DBName)
		}
		if c.has(crud.Update) && writable(f, crud.Update) {
			t.Run("patch/"+name, func(t *testing.T) { c.patch(t, f) })
		}
		if !writable(f, crud.Update) {
			t.Run("unwritable/"+name, func(t *testing.T) { c.unwritable(t, f) })
		}
		if writable(f, crud.Create) {
			c.rules(t, f)
		}
	}
	if c.tenants != nil {
		c.isolation(t)
	}
}

func writable(f *schema.Field, op crud.Op) bool {
	tag := f.Tag.Get("crud")
	return tag == "write" || tag == "create" && op == crud.Create
}

type contract[T any] struct {
	options
	resource *crud.Resource[T]
	valid    func() T
	spec     crud.Spec
	schema   *schema.Schema
	pk       *schema.Field
	last     *gorm.DB // of the last server
}

func (c *contract[T]) has(op crud.Op) bool { return slices.Contains(c.spec.Ops, op) }

// object is a JSON object, as sent and as answered.
type object map[string]json.RawMessage

// server is one mounted resource on an empty table.
type server[T any] struct {
	*contract[T]
	t      *testing.T
	db     *gorm.DB
	h      *gin.Engine
	tenant any // of the requests and of db, with Tenants
}

// serve stores the Rows too.
func (c *contract[T]) serve(t *testing.T) *server[T] {
	s := c.bare(t)
	s.addRows()
	return s
}

func (s *server[T]) addRows() {
	s.t.Helper()
	if s.rows == nil {
		return
	}
	for _, row := range s.rows() {
		if err := s.db.Create(row).Error; err != nil {
			s.t.Fatalf("storing %T from Rows: %v", row, err)
		}
	}
}

func (c *contract[T]) bare(t *testing.T) *server[T] {
	models := []any{new(T)}
	if c.rows != nil {
		models = append(models, c.rows()...)
	}
	if c.last != nil {
		c.last.Rollback() // or it keeps the ids of Rows locked in a test with two servers
	}
	c.last = DB(t, models...)
	s, h := &server[T]{contract: c, t: t, db: c.last}, gin.New()
	h.Use(func(c *gin.Context) {
		c.Next()
		for _, err := range c.Errors {
			t.Logf("%s %s: %v", c.Request.Method, c.Request.URL, err)
		}
	})
	h.Use(c.before...)
	if c.tenants != nil {
		s.db = guarded(t, s.db)
		s.as(c.tenants[0])
		h.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(tenant.With(c.Request.Context(), s.tenant)) })
	}
	c.resource.Mount(h, "/rows", s.db)
	s.h = h
	return s
}

// guarded opens its own handle on db's transaction first: Guard makes the handle
// it gets refuse tenants' models, and db is shared by the tests of the package.
func guarded(t *testing.T, db *gorm.DB) *gorm.DB {
	shared, err := gorm.Open(mysql.New(mysql.Config{Conn: db.Statement.ConnPool}), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	s, err := tenant.Guard(shared)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// as switches to another tenant, or to none if id is nil.
func (s *server[T]) as(id any) {
	s.tenant, s.db = id, s.db.WithContext(tenant.With(context.Background(), id))
}

type reply struct {
	request string
	status  int
	Message string
	Fields  map[string]string
	Data    json.RawMessage
}

func (s *server[T]) do(method, path string, body object) reply {
	s.t.Helper()
	sent := ""
	if body != nil {
		sent = string(encode(s.t, body))
	}
	w := httptest.NewRecorder()
	s.h.ServeHTTP(w, httptest.NewRequest(method, "/rows"+path, strings.NewReader(sent)))
	r := reply{request: strings.TrimSpace(method + " " + path + " " + sent), status: w.Code}
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		s.t.Fatalf("%s: %d, not an envelope: %s", r.request, w.Code, w.Body)
	}
	return r
}

func (s *server[T]) want(status int, r reply) reply {
	s.t.Helper()
	if r.status != status {
		s.t.Fatalf("%s: got %d %s %v, want %d", r.request, r.status, r.Message, r.Fields, status)
	}
	return r
}

// refused expects a 422 that names the field.
func (s *server[T]) refused(r reply, name string) {
	s.t.Helper()
	if s.want(422, r); r.Fields[name] == "" {
		s.t.Fatalf("%s: the 422 does not name %q: %v", r.request, name, r.Fields)
	}
}

func (s *server[T]) object(r reply) object {
	s.t.Helper()
	var o object
	if err := json.Unmarshal(s.want(200, r).Data, &o); err != nil {
		s.t.Fatalf("%s: data is not an object: %s", r.request, r.Data)
	}
	return o
}

// insert stores a valid row and returns it as the database has it.
func (s *server[T]) insert() *T {
	s.t.Helper()
	row := s.valid()
	if err := s.db.Omit(clause.Associations).Create(&row).Error; err != nil {
		s.t.Fatalf("storing a row from valid(): %v", err)
	}
	return s.stored(&row)
}

func (s *server[T]) find(row *T) *gorm.DB {
	id, _ := s.pk.ValueOf(context.Background(), reflect.ValueOf(row).Elem())
	return s.db.Where(clause.Eq{Column: clause.PrimaryColumn, Value: id})
}

func (s *server[T]) stored(row *T) *T {
	s.t.Helper()
	out := new(T)
	if err := s.find(row).Take(out).Error; err != nil {
		s.t.Fatalf("reading the row back: %v", err)
	}
	return out
}

func (s *server[T]) path(row *T) string {
	return "/" + url.PathEscape(text(encode(s.t, value(s.pk, row).Interface())))
}

func (c *contract[T]) create(t *testing.T) {
	s, row := c.serve(t), c.valid()
	body := s.body(&row)
	got := s.object(s.do("POST", "", body))
	s.same("the answer", got, body, slices.Collect(maps.Keys(body)))

	id := new(T)
	if err := json.Unmarshal(got[field.JSONName(c.pk)], value(c.pk, id).Addr().Interface()); err != nil {
		t.Fatalf("the answer has no id: %v", err)
	}
	stored := s.encodeRow(s.stored(id))
	s.same("the answer", got, stored, slices.Collect(maps.Keys(stored)))
}

func (c *contract[T]) get(t *testing.T) {
	s := c.serve(t)
	row := s.insert()
	want := s.encodeRow(row)
	s.same("the answer", s.object(s.do("GET", s.path(row), nil)), want, slices.Collect(maps.Keys(want)))
}

func (c *contract[T]) getMissing(t *testing.T) {
	s := c.serve(t)
	row := s.insert()
	if c.pk.IndirectFieldType.Kind() != reflect.String {
		s.want(404, s.do("GET", s.path(row)+"x", nil))
	}
	if err := s.find(row).Unscoped().Delete(new(T)).Error; err != nil {
		t.Fatal(err)
	}
	s.want(404, s.do("GET", s.path(row), nil))
}

type page struct {
	Items      []object
	Pagination struct{ Total int }
}

func (s *server[T]) list(query url.Values) page {
	s.t.Helper()
	r := s.want(200, s.do("GET", "?"+query.Encode(), nil))
	var p page
	if err := json.Unmarshal(r.Data, &p); err != nil {
		s.t.Fatalf("%s: not a list: %s", r.request, r.Data)
	}
	return p
}

func (c *contract[T]) page(t *testing.T) {
	s := c.serve(t)
	for range 3 {
		s.insert()
	}
	seen := map[string]bool{}
	for i, n := range []int{2, 1} {
		p := s.list(url.Values{"page": {strconv.Itoa(i + 1)}, "pageSize": {"2"}})
		if len(p.Items) != n || p.Pagination.Total != 3 {
			t.Fatalf("page %d of 3 rows, 2 a page: got %d rows and total %d", i+1, len(p.Items), p.Pagination.Total)
		}
		for _, item := range p.Items {
			seen[string(item[field.JSONName(c.pk)])] = true
		}
	}
	if len(seen) != 3 {
		t.Fatalf("the pages repeat or miss a row: ids %v", slices.Collect(maps.Keys(seen)))
	}
}

func (c *contract[T]) filter(t *testing.T, f *schema.Field) {
	s, name := c.serve(t), field.JSONName(f)
	v := value(f, s.insert())
	options := oneof(f)
	if options != nil || f.IndirectFieldType.Kind() != reflect.String {
		s.refused(s.do("GET", "?"+name+"=no+such+value", nil), name)
	}
	hit, miss := text(encode(t, v.Interface())), ""
	if i := slices.IndexFunc(options, func(o string) bool { return o != hit }); i >= 0 {
		miss = options[i]
	} else if different, ok := other(v); ok && options == nil {
		miss = text(encode(t, different.Interface()))
	}
	if hit == "null" || miss == "" {
		t.Logf("not covered: filter %s: valid() has no value to filter by, or there is no other", f.DBName)
		return
	}
	for rows, value := range []string{miss, hit} { // 0 rows, then 1
		query := url.Values{name: {value}}
		if p := s.list(query); len(p.Items) != rows || p.Pagination.Total != rows {
			t.Fatalf("?%s: got %d rows and total %d, want %d", query.Encode(), len(p.Items), p.Pagination.Total, rows)
		}
	}
}

// oneof returns the options of a field, or nil.
func oneof(f *schema.Field) []string {
	for _, rule := range strings.Split(f.Tag.Get("binding"), ",") {
		if options, ok := strings.CutPrefix(rule, "oneof="); ok {
			return strings.Fields(options)
		}
	}
	return nil
}

// patch stores another value and changes it back through the endpoint: the
// result is the valid row again, so no rule can object.
func (c *contract[T]) patch(t *testing.T, f *schema.Field) {
	s, name := c.serve(t), field.JSONName(f)
	row := s.insert()
	want := s.encodeRow(row)
	body := object{name: encode(t, value(f, row).Interface())}

	different, ok := other(value(f, row))
	if !ok {
		t.Logf("not covered: patch %s: no other %s to change from", name, f.FieldType)
		return
	}
	value(f, row).Set(different)
	if err := s.db.Model(row).Select(f.DBName).UpdateColumns(row).Error; err != nil {
		t.Logf("not covered: patch %s: no other value to change from: %v", name, err)
		return
	}

	var writables []string
	for _, f := range c.schema.Fields {
		if writable(f, crud.Create) {
			writables = append(writables, field.JSONName(f))
		}
	}
	got := s.object(s.do("PATCH", s.path(row), body))
	s.same("the answer", got, want, writables)
	s.same("the stored row", s.encodeRow(s.stored(row)), want, writables)
}

func (c *contract[T]) delete(t *testing.T) {
	s := c.serve(t)
	row, kept := s.insert(), s.insert()
	s.want(200, s.do("DELETE", s.path(row), nil))
	var n int64
	if err := s.find(row).Model(new(T)).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("the row is still there (%v)", err)
	}
	s.stored(kept)
}

// parent makes the row belong to one that is not there, and to one that only the
// other tenant has.
func (c *contract[T]) parent(t *testing.T, f *schema.Field, parent *schema.Schema) {
	name := field.JSONName(f)
	if row := c.valid(); value(f, &row).IsZero() {
		t.Logf("not covered: parent %s: valid() leaves it empty", name)
		return
	}
	refused := func(t *testing.T, s *server[T]) {
		row := c.valid()
		body := s.body(&row)
		if c.has(crud.Create) {
			s.refused(s.do("POST", "", body), name)
			s.empty()
		}
		different, ok := other(value(f, &row))
		if !c.has(crud.Update) || !writable(f, crud.Update) || !ok {
			return
		}
		value(f, &row).Set(different)
		if err := s.db.Omit(clause.Associations).Create(&row).Error; err != nil {
			t.Logf("not covered: patch %s to a missing row: no row to change: %v", name, err)
			return
		}
		s.refused(s.do("PATCH", s.path(&row), object{name: body[name]}), name)
	}
	t.Run("missing", func(t *testing.T) { refused(t, c.bare(t)) })
	if c.tenants != nil && parent.FieldsByDBName["tenant_id"] != nil {
		t.Run("tenant", func(t *testing.T) {
			s := c.bare(t)
			s.as(c.tenants[1])
			s.addRows()
			s.as(c.tenants[0])
			refused(t, s)
		})
	}
}

func (c *contract[T]) unwritable(t *testing.T, f *schema.Field) {
	name := field.JSONName(f)
	if c.has(crud.Create) && !writable(f, crud.Create) {
		s, row := c.serve(t), c.valid()
		body := s.body(&row)
		body[name] = encode(t, value(f, &row).Interface())
		s.refused(s.do("POST", "", body), name)
		s.empty()
	}
	if c.has(crud.Update) {
		s := c.serve(t)
		row := s.insert()
		s.refused(s.do("PATCH", s.path(row), object{name: encode(t, value(f, row).Interface())}), name)
	}
}

func (s *server[T]) empty() {
	s.t.Helper()
	var n int64
	if err := s.db.Model(new(T)).Count(&n).Error; err != nil || n != 0 {
		s.t.Fatalf("a refused request stored %d rows (%v)", n, err)
	}
}

// isolation sends requests of one tenant for the rows of the other.
func (c *contract[T]) isolation(t *testing.T) {
	a, b := c.tenants[0], c.tenants[1]
	type request struct {
		name, method, action string
		body                 object
	}
	var requests []request // for one row
	if c.has(crud.Get) {
		requests = append(requests, request{"get", "GET", "", nil})
	}
	if c.has(crud.Update) {
		body, row := object{}, c.valid()
		for _, f := range c.schema.Fields {
			if writable(f, crud.Update) {
				body[field.JSONName(f)] = encode(t, value(f, &row).Interface())
			}
		}
		requests = append(requests, request{"patch", "PATCH", "", body})
	}
	for _, name := range c.spec.Actions {
		requests = append(requests, request{"action/" + name, "POST", "/" + name, nil})
	}
	if c.has(crud.Delete) {
		requests = append(requests, request{"delete", "DELETE", "", nil})
	}

	for _, r := range requests {
		t.Run("tenant/"+r.name, func(t *testing.T) {
			s := c.serve(t)
			s.as(b)
			row := s.insert()
			s.as(a)
			s.want(404, s.do(r.method, s.path(row)+r.action, r.body))
			s.as(b)
			s.unchanged(row)
		})
	}
	if c.has(crud.List) {
		t.Run("tenant/list", func(t *testing.T) {
			s := c.serve(t)
			s.as(b)
			s.insert()
			s.insert()
			s.as(a)
			s.insert()
			if p := s.list(url.Values{}); len(p.Items) != 1 || p.Pagination.Total != 1 {
				t.Fatalf("1 own row and 2 of the other tenant: got %d rows and total %d", len(p.Items), p.Pagination.Total)
			}
		})
	}
	t.Run("tenant/unbound", func(t *testing.T) {
		s := c.serve(t)
		row := s.insert()
		refused := func(r reply) {
			if r.status < 400 {
				t.Errorf("%s without a tenant: got %d %s", r.request, r.status, r.Data)
			}
		}
		s.as(nil)
		for _, r := range requests {
			refused(s.do(r.method, s.path(row)+r.action, r.body))
		}
		if c.has(crud.List) {
			refused(s.do("GET", "", nil))
		}
		if c.has(crud.Create) {
			fresh := c.valid()
			refused(s.do("POST", "", s.body(&fresh)))
		}
		s.as(a)
		s.unchanged(row)
	})
	t.Run("tenant/lint", func(t *testing.T) {
		cmd := exec.Command("go", "env", "GOMOD")
		cmd.Dir = packageDir
		mod, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		tenant.Lint(t, filepath.Dir(string(mod)))
	})
}

func (s *server[T]) unchanged(row *T) {
	s.t.Helper()
	want := s.encodeRow(row)
	s.same("the stored row", s.encodeRow(s.stored(row)), want, slices.Collect(maps.Keys(want)))
}

// rules breaks each `binding` rule of a field that has a known way to break.
func (c *contract[T]) rules(t *testing.T, f *schema.Field) {
	name := field.JSONName(f)
	for _, rule := range strings.Split(f.Tag.Get("binding"), ",") {
		kind, param, _ := strings.Cut(rule, "=")
		var bad any
		switch {
		case kind == "" || kind == "omitempty" || kind == "omitzero" || kind == "omitnil":
			continue
		case kind == "required" && f.DefaultValueInterface == nil:
			// left out, or null
		case kind == "oneof" || kind == "max":
			bad = breaking(kind, param, f.IndirectFieldType.Kind())
		}
		if kind != "required" && bad == nil || kind == "required" && f.DefaultValueInterface != nil {
			t.Logf("not covered: %s: %s", name, rule)
			continue
		}
		t.Run(kind+"/"+name, func(t *testing.T) {
			if c.has(crud.Create) {
				s, row := c.serve(t), c.valid()
				body := s.body(&row)
				if delete(body, name); bad != nil {
					body[name] = encode(t, bad)
				}
				s.refused(s.do("POST", "", body), name)
				s.empty()
			}
			if c.has(crud.Update) && writable(f, crud.Update) {
				s := c.serve(t)
				row := s.insert()
				s.refused(s.do("PATCH", s.path(row), object{name: encode(t, bad)}), name)
			}
		})
	}
}

// breaking returns a value that violates oneof or max, or nil.
func breaking(rule, param string, k reflect.Kind) any {
	n, err := strconv.Atoi(param)
	switch {
	case rule == "oneof" && k == reflect.String:
		return "not " + param
	case rule == "max" && err != nil:
		return nil
	case rule == "max" && k == reflect.String:
		return strings.Repeat("x", n+1)
	case rule == "max" && k >= reflect.Int && k <= reflect.Float64:
		return n + 1
	}
	return nil
}

// body is what a client sends to create row: the fields it may write, except
// empty ones.
func (s *server[T]) body(row *T) object {
	body := object{}
	for _, f := range s.schema.Fields {
		if v := value(f, row); writable(f, crud.Create) && !v.IsZero() {
			body[field.JSONName(f)] = encode(s.t, v.Interface())
		}
	}
	return body
}

func (s *server[T]) encodeRow(row *T) object {
	s.t.Helper()
	var o object
	if err := json.Unmarshal(encode(s.t, row), &o); err != nil {
		s.t.Fatal(err)
	}
	return o
}

func (s *server[T]) same(what string, got, want object, names []string) {
	s.t.Helper()
	for _, name := range names {
		if !equal(got[name], want[name]) {
			s.t.Errorf("%s has %s = %s, want %s", what, name, got[name], want[name])
		}
	}
}

// equal compares JSON values. Times may differ by what a column rounds off.
func equal(a, b json.RawMessage) bool {
	var x, y any
	_, _ = json.Unmarshal(a, &x), json.Unmarshal(b, &y)
	if reflect.DeepEqual(x, y) {
		return true
	}
	var s, t time.Time
	if json.Unmarshal(a, &s) != nil || json.Unmarshal(b, &t) != nil || s.IsZero() || t.IsZero() {
		return false
	}
	return s.Sub(t).Abs() <= time.Second
}

func encode(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// text is a JSON value as it appears in a URL.
func text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil && string(raw) != "null" {
		return s
	}
	return string(raw)
}

func value(f *schema.Field, row any) reflect.Value {
	return f.ReflectValueOf(context.Background(), reflect.ValueOf(row).Elem())
}

// other returns a value that differs from v.
func other(v reflect.Value) (reflect.Value, bool) {
	out := reflect.New(v.Type()).Elem()
	if at, ok := v.Interface().(time.Time); ok {
		if at.IsZero() {
			at = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		out.Set(reflect.ValueOf(at.Add(time.Hour)))
		return out, true
	}
	switch k := v.Kind(); {
	case k == reflect.Pointer:
		elem := reflect.Zero(v.Type().Elem())
		if !v.IsNil() {
			elem = v.Elem()
		}
		elem, ok := other(elem)
		if ok {
			out.Set(reflect.New(elem.Type()))
			out.Elem().Set(elem)
		}
		return out, ok
	case k == reflect.Bool:
		out.SetBool(!v.Bool())
	case v.CanInt():
		out.SetInt(v.Int() ^ 1)
	case v.CanUint():
		out.SetUint(v.Uint() ^ 1)
	case v.CanFloat():
		if v.Float() != 1 {
			out.SetFloat(1)
		}
	case k == reflect.String && strings.HasPrefix(v.String(), "x"):
		out.SetString("y" + v.String()[1:])
	case k == reflect.String && v.Len() > 0:
		out.SetString("x" + string([]rune(v.String())[1:]))
	case k == reflect.String:
		out.SetString("x")
	default:
		return out, !v.IsZero()
	}
	return out, true
}
