package crud_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
)

const changed = "just changed by someone else: reload and try again"

// connections returns a pool, so that requests run in transactions of their own,
// and whether the server refuses to lock a row that changed after the first read
// of the transaction: MariaDB 11.8 does, 10.6 does not.
func connections(t *testing.T, models ...any) (db *gorm.DB, refuses bool) {
	t.Helper()
	db, err := gorm.Open(mysql.Open(crudtest.DSN(t)), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	require.NoError(t, db.AutoMigrate(models...))
	require.NoError(t, db.Raw("SELECT @@innodb_snapshot_isolation").Scan(&refuses).Error)
	return db, refuses
}

// A second request changes the row while the first is between its first read, here
// in the scope, and its lock on the row.
func TestConflict_RowChangedSinceFirstRead(t *testing.T) {
	db, refuses := connections(t, &widget{}, &part{})
	for _, first := range []struct{ method, path, body string }{
		{"PATCH", "", `{"name":"mine"}`},
		{"DELETE", "", ""},
		{"POST", "/rename", ""},
	} {
		t.Run(first.method, func(t *testing.T) {
			var second func()
			a := serveOn(t, widgets().Scope(func(_ *gin.Context, q *gorm.DB) *gorm.DB {
				if run := second; run != nil {
					second = nil
					require.NoError(t, q.Session(&gorm.Session{NewDB: true}).Find(&[]part{}).Error)
					run()
				}
				return q
			}).Action("rename", func(_ context.Context, _ *gorm.DB, w *widget) error {
				w.Name = "mine"
				return nil
			}), db)
			w := a.insert(widget{Name: "old"})
			second = func() { assert.Equal(t, 5, a.row(a.do("PATCH", id(w), `{"qty":5}`)).Qty) }

			r := a.do(first.method, id(w)+first.path, first.body)
			got := a.stored(w)
			assert.Equal(t, 5, got.Qty, "the second request's change stays")
			if refuses {
				assert.Equal(t, 409, r.Status)
				assert.Equal(t, changed, r.Message)
				assert.Equal(t, "old", got.Name)
				assert.False(t, got.DeletedAt.Valid)
				return
			}
			assert.Equal(t, 200, r.Status)
			assert.True(t, got.Name == "mine" || got.DeletedAt.Valid, "%+v", got)
		})
	}
}

type shelf struct{ ID uint64 }

type book struct {
	ID      uint64 `json:"id" gorm:"primaryKey"`
	ShelfID uint64 `json:"shelfId" crud:"write"`
	Shelf   *shelf `json:"-"` // with a foreign key
}

// The parent is deleted after the look-up and before the write.
func TestConflict_ParentDeletedSinceLookUp(t *testing.T) {
	db, refuses := connections(t, &shelf{}, &book{})
	h := gin.New()
	crud.New[book]().BeforeSave(func(_ context.Context, _ *gorm.DB, _, b *book) error {
		return db.Delete(&shelf{ID: b.ShelfID}).Error
	}).Mount(h, "/widgets", db)
	a := &client{t, db, h}
	newShelf := func() uint64 {
		var s shelf
		require.NoError(t, db.Create(&s).Error)
		return s.ID
	}
	stored := book{ShelfID: newShelf()}
	require.NoError(t, db.Create(&stored).Error)

	want := "conflicts with a related row"
	if refuses {
		want = changed
	}
	for method, path := range map[string]string{"POST": "", "PATCH": fmt.Sprint("/", stored.ID)} {
		r := a.do(method, path, fmt.Sprintf(`{"shelfId":%d}`, newShelf()))
		assert.Equal(t, 409, r.Status, method)
		assert.Equal(t, want, r.Message, method)
	}
}
