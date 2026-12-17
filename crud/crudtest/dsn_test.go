package crudtest_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
)

type counter struct {
	ID uint64
	N  int
}

// Two requests change one row at the same time: both have read it before either
// writes. Inside the transaction of DB they would share one connection.
func TestDSN_TwoRequestsAtOnce(t *testing.T) {
	g := connect(t)
	require.NoError(t, g.AutoMigrate(&counter{}))
	row := counter{N: 1}
	require.NoError(t, g.Create(&row).Error)

	var bothRead sync.WaitGroup
	bothRead.Add(2)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/add", func(c *gin.Context) {
		var was counter
		err := g.Take(&was, row.ID).Error
		bothRead.Done()
		bothRead.Wait()
		res := g.Model(&counter{}).Where("id = ? AND n = ?", was.ID, was.N).Update("n", was.N+1)
		switch {
		case err != nil || res.Error != nil:
			c.Status(http.StatusInternalServerError)
		case res.RowsAffected == 0:
			c.Status(http.StatusConflict)
		}
	})
	answers := make(chan int, 2)
	for range 2 {
		go func() {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("POST", "/add", nil))
			answers <- w.Code
		}()
	}
	assert.ElementsMatch(t, []int{200, 409}, []int{<-answers, <-answers})
	require.NoError(t, g.Take(&row, row.ID).Error)
	assert.Equal(t, 2, row.N)
}

// A package may test a resource with Run and race for its rows through DSN: the same
// tables and ids, and neither waits for the other or sees its rows.
func TestDSN_BesidesDBAndRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	g := connect(t).WithContext(ctx)
	require.NoError(t, g.AutoMigrate(&color{}, &bin{}))

	t.Run("DB has the row", func(t *testing.T) {
		require.NoError(t, crudtest.DB(t, &color{}).Create(&color{ID: 1}).Error)
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		require.NoError(t, g.WithContext(ctx).Create(&color{ID: 1}).Error)
	})
	t.Run("the service has the row", func(t *testing.T) {
		require.NoError(t, g.Save(&color{ID: 1}).Error)
		require.NoError(t, g.Create(&bin{ColorID: 1}).Error)
		request := g.Begin()
		defer request.Rollback()
		require.NoError(t, request.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&color{}, 1).Error)

		crudtest.Run(t, crud.New[bin](), func() bin { return bin{ColorID: 1} },
			crudtest.Rows(func() []any { return []any{&color{ID: 1}} }))

		var n int64
		require.NoError(t, g.Model(&bin{}).Count(&n).Error)
		assert.EqualValues(t, 1, n)
	})
}

func TestDSN_OneDatabasePerPackage(t *testing.T) {
	name := connect(t).Migrator().CurrentDatabase()
	assert.Regexp(t, `_[0-9a-f]{12}$`, name)
	assert.Equal(t, name, connect(t).Migrator().CurrentDatabase(), "a second test gets the same")
	assert.NotEqual(t, name, crudtest.DB(t).Migrator().CurrentDatabase())
}

func connect(t *testing.T) *gorm.DB {
	t.Helper()
	g, err := gorm.Open(mysql.Open(crudtest.DSN(t)), &gorm.Config{})
	require.NoError(t, err)
	pool, err := g.DB()
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	return g
}
