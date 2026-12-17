package crud_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	driver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
)

func ptr[V any](v V) *V { return &v }

func (a *client) stored(w widget) widget {
	a.t.Helper()
	var out widget
	require.NoError(a.t, a.db.Unscoped().Take(&out, w.ID).Error)
	return out
}

func TestPatch_OnlyPresentKeys(t *testing.T) {
	a := serve(t, widgets())
	w := a.insert(widget{Name: "a", Qty: 3, Code: ptr("c"), Limit: ptr(7), Labels: []string{"x"}, Active: true, Secret: "s"})
	got := a.row(a.do("PATCH", id(w), `{"qty":0}`))
	assert.Equal(t, 0, got.Qty)

	want := a.stored(w)
	assert.Equal(t, 0, want.Qty)
	want.Qty, want.UpdatedAt = 3, w.UpdatedAt
	want.CreatedAt = w.CreatedAt
	assert.Equal(t, w, want)
}

func TestPatch_StoresZeroValuesAndNull(t *testing.T) {
	a := serve(t, widgets())
	w := a.insert(widget{Code: ptr("c"), Limit: ptr(7), Labels: []string{"x"}})
	got := a.row(a.do("PATCH", id(w), `{"code":null,"limit":0,"labels":[]}`))
	assert.Nil(t, got.Code)
	assert.Equal(t, 0, *got.Limit)
	assert.Empty(t, a.stored(w).Labels)
}

func TestPatch_EmptyTakesDefault(t *testing.T) {
	a := serve(t, widgets())
	for _, body := range []string{`{"mode":""}`, `{"mode":null}`} {
		w := a.insert(widget{Mode: "manual"})
		assert.Equal(t, "auto", a.row(a.do("PATCH", id(w), body)).Mode, body)
	}
	w := a.insert(widget{Limit: ptr(7)})
	assert.Equal(t, 5, *a.row(a.do("PATCH", id(w), `{"limit":null}`)).Limit)
}

// A value that was already empty in the table is not the client's change.
func TestPatch_LeavesStoredNull(t *testing.T) {
	a := serve(t, widgets())
	w := a.insert(widget{})
	require.NoError(t, a.db.Model(&w).UpdateColumn("hint", nil).Error)
	assert.Nil(t, a.row(a.do("PATCH", id(w), `{"qty":1}`)).Hint)
}

func TestPatch_Invalid(t *testing.T) {
	a := serve(t, widgets())
	w := a.insert(widget{Name: "a", Owner: "me"})
	for body, fields := range map[string]map[string]string{
		`{"name":null}`:              {"name": "required"},
		`{"name":""}`:                {"name": "required"},
		`{"owner":"b"}`:              {"owner": "not writable"},
		`{"active":true,"id":9}`:     {"active": "not writable", "id": "not writable"},
		`{"qty":1,"mode":"x"}`:       {"mode": "oneof=auto manual"},
		`{"qty":"1"}`:                {"qty": "must be int"},
		`{"updatedAt":null,"qty":1}`: {"updatedAt": "not writable"},
	} {
		r := a.do("PATCH", id(w), body)
		assert.Equal(t, 422, r.Status, body)
		assert.Equal(t, fields, r.Fields, body)
	}
	got := a.stored(w)
	assert.Equal(t, "a", got.Name)
	assert.Equal(t, "me", got.Owner)
	assert.Equal(t, 0, got.Qty)
}

func TestPatch_NotFound(t *testing.T) {
	a := serve(t, widgets().Scope(ownerScope))
	w := a.insert(widget{Name: "a", Owner: "you"})
	assert.Equal(t, 404, a.do("PATCH", id(w), `{"name":"b"}`).Status)
	assert.Equal(t, 404, a.do("PATCH", "/1abc", `{"name":"b"}`).Status)
	assert.Equal(t, "a", a.stored(w).Name)
}

func TestPatch_Duplicate(t *testing.T) {
	a := serve(t, widgets())
	a.insert(widget{Code: ptr("c")})
	w := a.insert(widget{Code: ptr("d")})
	assert.Equal(t, 409, a.do("PATCH", id(w), `{"code":"c"}`).Status)
	assert.Equal(t, "d", *a.stored(w).Code)
}

func TestPatch_ValidatesMergedRow(t *testing.T) {
	calls := 0
	a := serve(t, widgets().BeforeSave(func(_ context.Context, tx *gorm.DB, old, w *widget) error {
		calls++
		assert.Equal(t, 1, old.Qty)
		assert.Equal(t, 2, w.Qty)
		assert.Equal(t, "a", w.Name)
		require.NoError(t, tx.Create(&part{WidgetID: w.ID}).Error)
		return api.Invalid("qty", "too many")
	}))
	w := a.insert(widget{Name: "a", Qty: 1})
	r := a.do("PATCH", id(w), `{"qty":2}`)
	assert.Equal(t, 422, r.Status)
	assert.Equal(t, map[string]string{"qty": "too many"}, r.Fields)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 1, a.stored(w).Qty)
	var parts int64
	require.NoError(t, a.db.Model(&part{}).Count(&parts).Error)
	assert.Zero(t, parts)
}

func TestPatch_HookChangesAreSaved(t *testing.T) {
	a := serve(t, widgets().BeforeSave(func(_ context.Context, _ *gorm.DB, old, w *widget) error {
		w.Secret = "by hook"
		if old != nil { // in place: old must not change with it
			*w.Limit = 9
			w.Labels[0] = "y"
		}
		return nil
	}))
	w := a.insert(widget{Limit: ptr(7), Labels: []string{"x"}})
	a.row(a.do("PATCH", id(w), `{"qty":1}`))
	got := a.stored(w)
	assert.Equal(t, "by hook", got.Secret)
	assert.Equal(t, 9, *got.Limit)
	assert.Equal(t, []string{"y"}, got.Labels)
}

func TestPatch_WritesOnlyChangedColumns(t *testing.T) {
	a := serve(t, widgets())
	w := a.insert(widget{Name: "a", Qty: 1})
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, a.db.Model(&w).UpdateColumn("updated_at", old).Error)

	a.row(a.do("PATCH", id(w), `{"qty":1}`))
	a.row(a.do("PATCH", id(w), `{}`))
	assert.WithinDuration(t, old, a.stored(w).UpdatedAt, 0)
	a.row(a.do("PATCH", id(w), `{"qty":2}`))
	assert.WithinDuration(t, time.Now(), a.stored(w).UpdatedAt, time.Minute)
}

func TestHook_UnknownErrorIsA500(t *testing.T) {
	a := serve(t, widgets().BeforeSave(func(_ context.Context, tx *gorm.DB, _, _ *widget) error {
		return tx.Take(&part{}, 99).Error // a missing parent is not a missing widget
	}))
	w := a.insert(widget{})
	r := a.do("PATCH", id(w), `{"qty":1}`)
	assert.Equal(t, 500, r.Status)
	assert.Equal(t, "server error", r.Message)
}

// ownDatabase is a pool on a separate database: the rows are really committed.
func ownDatabase(t *testing.T) *gorm.DB {
	base := crudtest.DB(t) // skips or fails without a server
	cfg, err := driver.ParseDSN(os.Getenv("QTOOLKIT_TEST_DSN"))
	require.NoError(t, err)
	require.NoError(t, base.Raw("SELECT DATABASE()").Scan(&cfg.DBName).Error)
	cfg.DBName += "_pool"
	require.NoError(t, base.Exec("CREATE DATABASE IF NOT EXISTS "+cfg.DBName).Error)
	db, err := gorm.Open(mysql.Open(cfg.FormatDSN()), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, db.Exec("DROP DATABASE "+cfg.DBName).Error)
		pool, _ := db.DB()
		pool.Close()
	})
	require.NoError(t, db.AutoMigrate(&widget{}, &part{}))
	return db
}

func TestPatch_Concurrent(t *testing.T) {
	a := serveOn(t, widgets(), ownDatabase(t))
	w := a.insert(widget{Name: "n0"})
	for i := 1; i <= 50; i++ {
		var wg sync.WaitGroup
		for _, body := range []string{fmt.Sprintf(`{"name":"n%d"}`, i), fmt.Sprintf(`{"qty":%d}`, i)} {
			wg.Go(func() { assert.Equal(t, 200, a.do("PATCH", id(w), body).Status) })
		}
		wg.Wait()
		got := a.stored(w)
		require.Equal(t, fmt.Sprintf("n%d", i), got.Name)
		require.Equal(t, i, got.Qty)
	}
}

// A hook that reads the row must see the other request's change: writing only
// the changed columns is not enough.
func TestAction_ConcurrentIncrements(t *testing.T) {
	a := serveOn(t, widgets().Action("add", func(_ context.Context, _ *gorm.DB, w *widget) error {
		w.Qty++
		return nil
	}), ownDatabase(t))
	w := a.insert(widget{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				assert.Equal(t, 200, a.do("POST", id(w)+"/add", "").Status)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, 40, a.stored(w).Qty)
}

func TestAction_SavesChanges(t *testing.T) {
	a := serve(t, widgets().Scope(ownerScope).Action("give", func(_ context.Context, _ *gorm.DB, w *widget) error {
		w.Active, w.Owner, w.Mode = true, "you", ""
		return nil
	}))
	w := a.insert(widget{Name: "a", Owner: "me", Mode: "manual"})
	got := a.row(a.do("POST", id(w)+"/give", ""))
	assert.True(t, got.Active)
	assert.Equal(t, "you", got.Owner) // now out of scope, still answered
	assert.Equal(t, "auto", got.Mode)
	assert.True(t, a.stored(w).Active)
	assert.Equal(t, 404, a.do("POST", id(w)+"/give", "").Status)
}

func TestAction_ErrorRollsBack(t *testing.T) {
	a := serve(t, widgets().Action("stop", func(_ context.Context, tx *gorm.DB, w *widget) error {
		w.Active = true
		require.NoError(t, tx.Create(&part{WidgetID: w.ID}).Error)
		require.NoError(t, tx.Model(w).Update("qty", 9).Error)
		return api.NewError(409, "stopped")
	}))
	w := a.insert(widget{})
	r := a.do("POST", id(w)+"/stop", "")
	assert.Equal(t, 409, r.Status)
	assert.Equal(t, "stopped", r.Message)
	got := a.stored(w)
	assert.False(t, got.Active)
	assert.Equal(t, 0, got.Qty)
	var parts int64
	require.NoError(t, a.db.Model(&part{}).Count(&parts).Error)
	assert.Zero(t, parts)
}

func TestAction_Use(t *testing.T) {
	ran := false
	a := serve(t, widgets().
		Action("go", func(context.Context, *gorm.DB, *widget) error { ran = true; return nil }).
		Use("go", func(c *gin.Context) { api.Fail(c, api.NewError(403, "no")) }))
	assert.Equal(t, 403, a.do("POST", id(a.insert(widget{}))+"/go", "").Status)
	assert.False(t, ran)
}

func TestDelete_SoftDelete(t *testing.T) {
	a := serve(t, widgets())
	w, other := a.insert(widget{}), a.insert(widget{})
	r := a.do("DELETE", id(w), "")
	assert.Equal(t, 200, r.Status)
	assert.Equal(t, 404, a.do("GET", id(w), "").Status)
	assert.Equal(t, 404, a.do("DELETE", id(w), "").Status)
	assert.True(t, a.stored(w).DeletedAt.Valid)
	assert.Equal(t, 200, a.do("GET", id(other), "").Status)
}

func TestDelete_Scope(t *testing.T) {
	a := serve(t, widgets().Scope(ownerScope))
	w := a.insert(widget{Owner: "you"})
	assert.Equal(t, 404, a.do("DELETE", id(w), "").Status)
	assert.False(t, a.stored(w).DeletedAt.Valid)
}

type parent struct {
	ID       uint64 `json:"id" gorm:"primaryKey"`
	Children []child
}

type child struct {
	ID       uint64 `json:"id" gorm:"primaryKey"`
	ParentID uint64 `json:"parentId" crud:"write"`
}

func TestForeignKey_Conflict(t *testing.T) {
	db := crudtest.DB(t, &parent{}, &child{})
	h := gin.New()
	crud.New[parent]().Mount(h, "/widgets", db)
	crud.New[child]().Mount(h, "/widgets/children", db)
	a := &client{t, db, h}
	p := parent{Children: []child{{}}}
	require.NoError(t, db.Create(&p).Error)

	assert.Equal(t, 409, a.do("DELETE", fmt.Sprintf("/%d", p.ID), "").Status)
	assert.Equal(t, 409, a.do("POST", "/children", `{"parentId":99999}`).Status)
	assert.Equal(t, 409, a.do("PATCH", fmt.Sprintf("/children/%d", p.Children[0].ID), `{"parentId":99999}`).Status)
}

func TestChange_PanicRollsBack(t *testing.T) {
	a := serve(t, widgets().Action("panic", func(_ context.Context, tx *gorm.DB, w *widget) error {
		require.NoError(t, tx.Model(w).Update("qty", 9).Error)
		panic(errors.New("boom"))
	}))
	w := a.insert(widget{})
	assert.PanicsWithError(t, "boom", func() { a.do("POST", id(w)+"/panic", "") })
	assert.Equal(t, 0, a.stored(w).Qty)
}

type tight struct {
	ID    uint64 `json:"id" gorm:"primaryKey"`
	Text  string `json:"text" gorm:"size:5;not null" crud:"write"`
	Small int    `json:"small" gorm:"type:tinyint;not null" crud:"write"`
	Need  *int   `json:"need" gorm:"not null" crud:"write"`
	Inner string `json:"inner" gorm:"size:5;not null"`
}

// What the column refuses is the client's mistake if the client may write it.
func TestColumnLimits(t *testing.T) {
	db := crudtest.DB(t, &tight{}, &widget{}, &part{})
	var inner string
	other := false
	h := gin.New()
	crud.New[tight]().BeforeSave(func(_ context.Context, tx *gorm.DB, _, row *tight) error {
		row.Inner = inner
		if other {
			return tx.Create(&tight{Text: "too long", Need: ptr(1)}).Error
		}
		return nil
	}).Mount(h, "/widgets", db)
	a := &client{t, db, h}
	r := a.do("POST", "", `{"text":"a","need":1}`)
	require.Equal(t, 200, r.Status)
	w := a.row(r)

	for body, fields := range map[string]map[string]string{
		`{"text":"123456","need":1}`:        {"text": "too long"},
		`{"text":"a","need":1,"small":128}`: {"small": "out of range"},
		`{"text":"a","need":null}`:          {"need": "required"},
	} {
		for _, r := range []reply{a.do("POST", "", body), a.do("PATCH", id(w), body)} {
			assert.Equal(t, 422, r.Status, body)
			assert.Equal(t, fields, r.Fields, body)
		}
	}
	inner = "123456"
	assert.Equal(t, 500, a.do("PATCH", id(w), `{"small":1}`).Status, "not a client field")
	inner, other = "", true
	assert.Equal(t, 500, a.do("PATCH", id(w), `{"small":1}`).Status, "a hook's own statement")
}
