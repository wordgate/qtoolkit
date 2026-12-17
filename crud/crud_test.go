package crud_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
)

func init() { gin.SetMode(gin.TestMode) }

type widget struct {
	ID        uint64         `json:"id" gorm:"primaryKey"`
	CreatedAt time.Time      `json:"createdAt"`
	UpdatedAt time.Time      `json:"updatedAt"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`

	Name   string   `json:"name" gorm:"size:20;not null" crud:"write" binding:"required,max=20"`
	Code   *string  `json:"code" gorm:"size:20;unique" crud:"write"`
	Mode   string   `json:"mode" gorm:"size:20;not null;default:auto" crud:"write" binding:"oneof=auto manual"`
	Qty    int      `json:"qty" gorm:"not null;default:0" crud:"write"`
	Limit  *int     `json:"limit" gorm:"not null;default:5" crud:"write"`
	Hint   *string  `json:"hint" gorm:"size:20;default:none" crud:"write"`
	Labels []string `json:"labels" gorm:"serializer:json" crud:"write"`
	Active bool     `json:"active" gorm:"not null;default:false"`
	Owner  string   `json:"owner" gorm:"size:20;not null;default:''" crud:"create"`
	Secret string   `json:"-" gorm:"size:20;not null;default:''"`
	Parts  []part   `json:"parts"`
}

type part struct {
	ID       uint64 `json:"id" gorm:"primaryKey"`
	WidgetID uint64 `json:"widgetId"`
}

func widgets() *crud.Resource[widget] {
	return crud.New[widget]().Filter("active", "owner", "qty", "mode").Search("name").Sort("-created_at", "qty")
}

// api is a client of one mounted resource.
type client struct {
	t  *testing.T
	db *gorm.DB
	h  *gin.Engine
}

func serve(t *testing.T, r *crud.Resource[widget]) *client {
	db := crudtest.DB(t, &widget{}, &part{})
	return serveOn(t, r, db)
}

func serveOn(t *testing.T, r *crud.Resource[widget], db *gorm.DB) *client {
	h := gin.New()
	h.Use(func(c *gin.Context) {
		c.Next()
		for _, err := range c.Errors {
			t.Logf("%s %s: %v", c.Request.Method, c.Request.URL, err)
		}
	})
	r.Mount(h, "/widgets", db)
	return &client{t, db, h}
}

type reply struct {
	Status  int
	Code    int
	Message string
	Fields  map[string]string
	Data    json.RawMessage
}

func (a *client) do(method, path, body string) reply {
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, httptest.NewRequest(method, "/widgets"+path, strings.NewReader(body)))
	var r reply
	require.NoError(a.t, json.Unmarshal(w.Body.Bytes(), &r), "%s %s: %d %s", method, path, w.Code, w.Body)
	r.Status = w.Code
	return r
}

func (a *client) row(r reply) widget {
	a.t.Helper()
	require.Equal(a.t, 200, r.Status, "%s %v", r.Message, r.Fields)
	var w widget
	require.NoError(a.t, json.Unmarshal(r.Data, &w))
	return w
}

type page struct {
	Items      []widget
	Pagination struct {
		Page, PageSize int
		Total          int64
	}
}

func (a *client) list(query string) page {
	a.t.Helper()
	r := a.do("GET", query, "")
	require.Equal(a.t, 200, r.Status, "%s %v", r.Message, r.Fields)
	var p page
	require.NoError(a.t, json.Unmarshal(r.Data, &p))
	return p
}

func (p page) names() []string {
	names := []string{}
	for _, w := range p.Items {
		names = append(names, w.Name)
	}
	return names
}

func (a *client) insert(w widget) widget {
	a.t.Helper()
	if w.Name == "" {
		w.Name = "w"
	}
	require.NoError(a.t, a.db.Create(&w).Error)
	return w
}

func (a *client) count() (n int64) {
	a.t.Helper()
	require.NoError(a.t, a.db.Model(&widget{}).Count(&n).Error)
	return n
}

func id(w widget) string { return fmt.Sprintf("/%d", w.ID) }

func TestCreate_ReadsBackDefaults(t *testing.T) {
	a := serve(t, widgets())
	w := a.row(a.do("POST", "", `{"name":"a"}`))
	assert.NotZero(t, w.ID)
	assert.Equal(t, "auto", w.Mode)
	assert.Equal(t, 5, *w.Limit)
	assert.WithinDuration(t, time.Now(), w.CreatedAt, time.Minute)

	w = a.row(a.do("POST", "", `{"name":"b","mode":"","qty":3,"owner":"me","limit":0,"labels":["x"]}`))
	assert.Equal(t, "auto", w.Mode)
	assert.Equal(t, 3, w.Qty)
	assert.Equal(t, "me", w.Owner)
	assert.Equal(t, 0, *w.Limit)
	assert.Equal(t, []string{"x"}, w.Labels)
}

func TestCreate_RejectsUnwritable(t *testing.T) {
	a := serve(t, widgets())
	for _, key := range []string{"active", "id", "createdAt", "Name", "DeletedAt", "secret", "nope"} {
		r := a.do("POST", "", fmt.Sprintf(`{"name":"a",%q:null}`, key))
		assert.Equal(t, 422, r.Status, key)
		assert.Equal(t, map[string]string{key: "not writable"}, r.Fields)
	}
	assert.Zero(t, a.count())
}

func TestCreate_AssociationInBodyRejected(t *testing.T) {
	a := serve(t, widgets())
	r := a.do("POST", "", `{"name":"a","parts":[{"id":1}]}`)
	assert.Equal(t, 422, r.Status)
	assert.Equal(t, map[string]string{"parts": "not writable"}, r.Fields)
	assert.Zero(t, a.count())
}

func TestCreate_AssociationFromHookNotWritten(t *testing.T) {
	a := serve(t, widgets().BeforeSave(func(_ context.Context, _ *gorm.DB, _, w *widget) error {
		w.Parts = []part{{}}
		return nil
	}))
	a.row(a.do("POST", "", `{"name":"a"}`))
	var n int64
	require.NoError(t, a.db.Model(&part{}).Count(&n).Error)
	assert.Zero(t, n)
}

func TestCreate_Invalid(t *testing.T) {
	a := serve(t, widgets())
	for body, fields := range map[string]map[string]string{
		`{}`:                               {"name": "required"},
		`{"name":null}`:                    {"name": "required"},
		`{"name":"a","mode":"x"}`:          {"mode": "oneof=auto manual"},
		`{"name":1,"qty":"1"}`:             {"name": "must be string", "qty": "must be int"},
		`{"name":"a","limit":1.5}`:         {"limit": "must be int"},
		`{"name":`:                         {"body": "invalid JSON"},
		`[]`:                               {"body": "invalid JSON"},
		`{"name":"a"}{"name":"b"}`:         {"body": "invalid JSON"},
		strings.Repeat(" ", 1<<20) + `{}`:  {"body": "larger than 1 MiB"},
		`{"name":"123456789012345678901"}`: {"name": "max=20"},
	} {
		r := a.do("POST", "", body)
		assert.Equal(t, 422, r.Status, "%.40s", body)
		assert.Equal(t, fields, r.Fields, "%.40s", body)
	}
	assert.Zero(t, a.count())
}

func TestCreate_Duplicate(t *testing.T) {
	a := serve(t, widgets())
	a.row(a.do("POST", "", `{"name":"a","code":"c"}`))
	r := a.do("POST", "", `{"name":"b","code":"c"}`)
	assert.Equal(t, 409, r.Status)
	assert.Equal(t, "already exists", r.Message)
	assert.EqualValues(t, 1, a.count())
}

func TestCreate_DuplicateWithTranslateError(t *testing.T) {
	db := crudtest.DB(t, &widget{}, &part{})
	db.Config.TranslateError = true
	t.Cleanup(func() { db.Config.TranslateError = false })
	a := serveOn(t, widgets(), db)
	a.row(a.do("POST", "", `{"name":"a","code":"c"}`))
	assert.Equal(t, 409, a.do("POST", "", `{"name":"b","code":"c"}`).Status)
}

func TestGet(t *testing.T) {
	a := serve(t, widgets())
	w := a.insert(widget{Name: "a", Secret: "s"})
	r := a.do("GET", id(w), "")
	assert.Equal(t, "a", a.row(r).Name)
	assert.NotContains(t, string(r.Data), "ecret")
}

func TestGet_BadID(t *testing.T) {
	a := serve(t, widgets())
	w := a.insert(widget{})
	for _, bad := range []string{
		fmt.Sprintf("/%dabc", w.ID), fmt.Sprintf("/0x%x", w.ID), fmt.Sprintf("/0%d", w.ID),
		fmt.Sprintf("/%d.0", w.ID), "/-1", "/null", "/0", "/99999999999999999999", "/1%20OR%201=1",
	} {
		assert.Equal(t, 404, a.do("GET", bad, "").Status, bad)
	}
}

func TestList_Page(t *testing.T) {
	a := serve(t, widgets())
	at := time.Now().Truncate(time.Second)
	for range 25 {
		a.insert(widget{CreatedAt: at})
	}
	seen := map[uint64]bool{}
	for i, n := range []int{10, 10, 5, 0} {
		p := a.list(fmt.Sprintf("?page=%d&pageSize=10", i+1))
		assert.Len(t, p.Items, n)
		assert.EqualValues(t, 25, p.Pagination.Total)
		for _, w := range p.Items {
			assert.False(t, seen[w.ID], "id %d repeated", w.ID)
			seen[w.ID] = true
		}
	}
	assert.Len(t, seen, 25)
	assert.Contains(t, string(a.do("GET", "?page=9", "").Data), `"items":[]`)
}

func TestList_FilterStrict(t *testing.T) {
	a := serve(t, widgets())
	a.insert(widget{Name: "on", Active: true, Qty: 1})
	a.insert(widget{Name: "off", Owner: "null"})

	for query, fields := range map[string]map[string]string{
		"?active=zzz":      {"active": "must be bool"},
		"?active=1":        {"active": "must be bool"},
		"?active=":         {"active": "must be bool"},
		"?qty=1x":          {"qty": "must be int"},
		"?qty=null":        {"qty": "must be int"},
		"?qty=x&active=x":  {"qty": "must be int", "active": "must be bool"},
		"?mode=nope":       {"mode": "oneof=auto manual"},
		"?sort=secret":     {"sort": "oneof=createdAt qty"},
		"?sort=created_at": {"sort": "oneof=createdAt qty"},
		"?sort=qty;drop":   nil,
		"?sort=-qty,name":  {"sort": "oneof=createdAt qty"},
	} {
		r := a.do("GET", strings.ReplaceAll(query, ";", "%3B"), "")
		assert.Equal(t, 422, r.Status, query)
		if fields != nil {
			assert.Equal(t, fields, r.Fields, query)
		}
	}
	assert.Equal(t, []string{"off"}, a.list("?active=false").names())
	assert.Equal(t, []string{"on"}, a.list("?active=true&qty=1").names())
	assert.Equal(t, []string{"off"}, a.list("?owner=null").names())
	assert.Equal(t, []string{"on"}, a.list("?owner=").names())
	assert.Empty(t, a.list("?active=true&qty=0").Items)
	assert.Empty(t, a.list("?mode=manual").Items)
}

func TestList_Sort(t *testing.T) {
	a := serve(t, widgets())
	at := time.Now().Truncate(time.Second)
	a.insert(widget{Name: "old", Qty: 2, CreatedAt: at.Add(-time.Hour)})
	a.insert(widget{Name: "new", Qty: 1, CreatedAt: at})
	assert.Equal(t, []string{"new", "old"}, a.list("").names())
	assert.Equal(t, []string{"old", "new"}, a.list("?sort=createdAt").names())
	assert.Equal(t, []string{"new", "old"}, a.list("?sort=qty").names())
	assert.Equal(t, []string{"old", "new"}, a.list("?sort=-qty").names())

	a = serveOn(t, crud.New[widget](), a.db)
	assert.Equal(t, []string{"old", "new"}, a.list("").names())
}

func TestList_SearchEscapes(t *testing.T) {
	a := serve(t, widgets())
	for _, name := range []string{"50% off", "a_b", "acb", "wow!", `back\slash`, "Plain"} {
		a.insert(widget{Name: name})
	}
	for q, want := range map[string][]string{
		"%25": {"50% off"}, "_": {"a_b"}, "!": {"wow!"}, "%5C": {`back\slash`}, "lai": {"Plain"}, "%27": {},
	} {
		assert.Equal(t, want, a.list("?q="+q).names(), q)
	}
	assert.Len(t, a.list("?q=").Items, 6)
}

// One search column must not turn the other conditions into alternatives.
func TestList_SearchKeepsOtherConditions(t *testing.T) {
	a := serve(t, widgets())
	a.insert(widget{Name: "ax", Owner: "me"})
	a.insert(widget{Name: "ay", Owner: "you"})
	gone := a.insert(widget{Name: "az", Owner: "me"})
	require.NoError(t, a.db.Delete(&gone).Error)
	assert.Equal(t, []string{"ax"}, a.list("?q=a&owner=me").names())

	a = serveOn(t, crud.New[widget]().Filter("owner").Search("name", "mode"), a.db)
	assert.Equal(t, []string{"ax"}, a.list("?q=a&owner=me").names())
}

func ownerScope(_ *gin.Context, q *gorm.DB) *gorm.DB { return q.Where("owner = ?", "me") }

func TestScope_AppliesToGet(t *testing.T) {
	a := serve(t, widgets().Scope(ownerScope))
	mine, other := a.insert(widget{Name: "a", Owner: "me"}), a.insert(widget{Name: "b", Owner: "you"})
	assert.Equal(t, 200, a.do("GET", id(mine), "").Status)
	assert.Equal(t, 404, a.do("GET", id(other), "").Status)
	assert.Equal(t, []string{"a"}, a.list("").names())
	assert.Empty(t, a.list("?owner=you").Items)
}

// "mine or public" must not become "this id and mine, or anything public".
// GORM adds parentheses only in some of these spellings.
func TestScope_OrStaysGrouped(t *testing.T) {
	for name, scope := range map[string]func(q *gorm.DB) *gorm.DB{
		"chained":  func(q *gorm.DB) *gorm.DB { return q.Where("owner = ?", "me").Or("active = ?", true) },
		"or first": func(q *gorm.DB) *gorm.DB { return q.Or("owner = ?", "me").Or("active = ?", true) },
		"fragment": func(q *gorm.DB) *gorm.DB { return q.Where("owner = ? OR active = ?", "me", true) },
		"named": func(q *gorm.DB) *gorm.DB {
			return q.Where("owner = @me OR active = @on", sql.Named("me", "me"), sql.Named("on", true))
		},
		"newline": func(q *gorm.DB) *gorm.DB { return q.Where("owner = ?\nOR active = ?", "me", true) },
		"tab":     func(q *gorm.DB) *gorm.DB { return q.Where("owner = ?\tor\tactive = ?", "me", true) },
		"pipes":   func(q *gorm.DB) *gorm.DB { return q.Where("owner = ? || active = ?", "me", true) },
		"clause": func(q *gorm.DB) *gorm.DB {
			return q.Where(clause.Or(clause.Eq{Column: "owner", Value: "me"}, clause.Eq{Column: "active", Value: true}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := serve(t, widgets().Scope(func(_ *gin.Context, q *gorm.DB) *gorm.DB { return scope(q) }))
			mine := a.insert(widget{Name: "mine", Owner: "me"})
			public := a.insert(widget{Name: "public", Owner: "you", Active: true})
			other := a.insert(widget{Name: "other", Owner: "you"})
			gone := a.insert(widget{Name: "gone", Owner: "me"})
			require.NoError(t, a.db.Delete(&gone).Error)
			assert.Equal(t, "mine", a.row(a.do("GET", id(mine), "")).Name)
			assert.Equal(t, "public", a.row(a.do("GET", id(public), "")).Name)
			assert.Equal(t, 404, a.do("GET", id(other), "").Status)
			assert.Equal(t, 404, a.do("GET", id(gone), "").Status)
			assert.Equal(t, []string{"public", "mine"}, a.list("?sort=-createdAt").names())
			assert.Equal(t, []string{"mine"}, a.list("?active=false").names())
			assert.Equal(t, []string{"mine"}, a.list("?q=mine").names())
		})
	}
}

// GORM runs q.Scopes(f) after the conditions were grouped: refuse, do not leak.
func TestScope_DeferredIsRefused(t *testing.T) {
	a := serve(t, widgets().Scope(func(_ *gin.Context, q *gorm.DB) *gorm.DB {
		return q.Scopes(func(q *gorm.DB) *gorm.DB { return q.Where("owner = ?", "me").Or("active = ?", true) })
	}))
	w := a.insert(widget{Owner: "me"})
	assert.Equal(t, 500, a.do("GET", id(w), "").Status)
	assert.Equal(t, 500, a.do("GET", "", "").Status)
	assert.Equal(t, 500, a.do("DELETE", id(w), "").Status)
	assert.False(t, a.stored(w).DeletedAt.Valid)
}

func TestOnly(t *testing.T) {
	a := serve(t, widgets().Only(crud.List))
	w := a.insert(widget{})
	assert.Len(t, a.list("").Items, 1)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, httptest.NewRequest("GET", "/widgets"+id(w), nil))
	assert.Equal(t, 404, rec.Code)
	assert.NotContains(t, rec.Body.String(), "not found\"")
	assert.Len(t, a.h.Routes(), 1)
}

func TestUse_RunsBeforeHandler(t *testing.T) {
	a := serve(t, widgets().Use(crud.Create, func(c *gin.Context) {
		c.AbortWithStatusJSON(403, gin.H{"code": 403})
	}))
	assert.Equal(t, 403, a.do("POST", "", `{"name":"a"}`).Status)
	assert.Equal(t, 200, a.do("GET", "", "").Status)
	assert.Zero(t, a.count())
}

func TestMount_Panics(t *testing.T) {
	type Key struct {
		ID uint64 `json:"id" gorm:"primaryKey"`
	}
	type intDefault struct {
		Key
		Qty int `json:"qty" gorm:"default:5"`
	}
	type boolDefault struct {
		Key
		On bool `json:"on" gorm:"default:true" crud:"write"`
	}
	type badTag struct {
		Key
		Qty int `json:"qty" crud:"wirte"`
	}
	type hidden struct {
		Key
		Qty int `json:"-" crud:"write"`
	}
	type relation struct {
		Key
		Parts []part `json:"parts" gorm:"foreignKey:WidgetID" crud:"write"`
	}
	type writableKey struct {
		ID uint64 `json:"id" gorm:"primaryKey" crud:"write"`
	}
	type twoKeys struct {
		A uint64 `json:"a" gorm:"primaryKey"`
		B uint64 `json:"b" gorm:"primaryKey"`
	}
	type region struct {
		Country string `gorm:"primaryKey"`
		Code    string `gorm:"primaryKey"`
	}
	type twoColumns struct {
		Key
		Country string  `json:"country"`
		Code    string  `json:"code" crud:"write"`
		Region  *region `json:"-" gorm:"foreignKey:Country,Code"`
	}
	noop := func(context.Context, *gorm.DB, *widget) error { return nil }
	db := crudtest.DB(t)
	for want, mount := range map[string]func(g gin.IRouter){
		"Qty: default 5 needs a pointer":               func(g gin.IRouter) { crud.New[intDefault]().Mount(g, "/x", db) },
		"On: default true needs a pointer":             func(g gin.IRouter) { crud.New[boolDefault]().Mount(g, "/x", db) },
		`Qty: unknown tag crud:"wirte"`:                func(g gin.IRouter) { crud.New[badTag]().Mount(g, "/x", db) },
		"Qty: writable without a JSON name":            func(g gin.IRouter) { crud.New[hidden]().Mount(g, "/x", db) },
		"Parts: writable without a column":             func(g gin.IRouter) { crud.New[relation]().Mount(g, "/x", db) },
		"ID: a primary key cannot be updated":          func(g gin.IRouter) { crud.New[writableKey]().Mount(g, "/x", db) },
		"needs one primary key":                        func(g gin.IRouter) { crud.New[twoKeys]().Mount(g, "/x", db) },
		"Region: needs one column to point to its row": func(g gin.IRouter) { crud.New[twoColumns]().Mount(g, "/x", db) },
		"widget: /a/:id/x: :id is the row, ":           func(g gin.IRouter) { widgets().Mount(g, "/a/:id/x", db) },
		"widget: /b/:id/c/x: :id is the row, ":         func(g gin.IRouter) { widgets().Mount(g.Group("/b/:id/c"), "/x", db) },
		`unknown column "nope"`:                        func(g gin.IRouter) { widgets().Filter("nope").Mount(g, "/x", db) },
		`unknown column "isActive"`:                    func(g gin.IRouter) { widgets().Search("isActive").Mount(g, "/x", db) },
		`unknown column "-qty"`:                        func(g gin.IRouter) { widgets().Sort("qty", "-qty").Mount(g, "/x", db) },
		`column "secret" has no JSON name`:             func(g gin.IRouter) { widgets().Filter("secret").Mount(g, "/x", db) },
		`unknown operation "lsit"`:                     func(g gin.IRouter) { widgets().Only("lsit").Mount(g, "/x", db) },
		`unknown operation "publsh"`:                   func(g gin.IRouter) { widgets().Action("publish", noop).Use("publsh").Mount(g, "/x", db) },
		`action "publish" declared twice`:              func(g gin.IRouter) { widgets().Action("publish", noop).Action("publish", noop).Mount(g, "/x", db) },
		`action "delete" has the name of an oper`:      func(g gin.IRouter) { widgets().Action("delete", noop).Mount(g, "/x", db) },
	} {
		t.Run(want, func(t *testing.T) {
			defer func() { assert.Contains(t, fmt.Sprint(recover()), want) }()
			mount(gin.New())
		})
	}
}

func TestMount_BelowAnotherParameter(t *testing.T) {
	db, h := crudtest.DB(t, &widget{}, &part{}), gin.New()
	widgets().Mount(h.Group("/makers/:maker"), "/widgets", db)
	w := widget{Name: "w"}
	require.NoError(t, db.Create(&w).Error)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/makers/7/widgets"+id(w), nil))
	assert.Equal(t, 200, rec.Code, rec.Body)
}

func TestMount_Twice(t *testing.T) {
	r := widgets()
	a := serve(t, r)
	n := len(a.h.Routes())
	r.Mount(a.h, "/again", a.db)
	assert.Len(t, a.h.Routes(), 2*n)
}
