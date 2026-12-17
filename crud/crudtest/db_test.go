package crudtest_test

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wordgate/qtoolkit/crud/crudtest"
)

type note struct {
	ID   uint64
	Text string
}

func TestDB_RollsBack(t *testing.T) {
	for range 2 {
		t.Run("", func(t *testing.T) {
			db := crudtest.DB(t, &note{})
			var n int64
			require.NoError(t, db.Model(&note{}).Count(&n).Error)
			assert.Zero(t, n)
			require.NoError(t, db.Create(&note{Text: "x"}).Error)
		})
	}
}

func TestDB_OwnDatabase(t *testing.T) {
	var name string
	require.NoError(t, crudtest.DB(t).Raw("SELECT DATABASE()").Scan(&name).Error)
	assert.Regexp(t, `_[0-9a-f]{12}$`, name)
}

type recorder struct {
	testing.TB
	said string
}

func (r *recorder) Helper()           {}
func (r *recorder) Fatal(args ...any) { r.said = "fatal: " + fmt.Sprint(args...); runtime.Goexit() }
func (r *recorder) Skip(args ...any)  { r.said = "skip: " + fmt.Sprint(args...); runtime.Goexit() }

func TestDB_MissingDSN(t *testing.T) {
	t.Setenv("QTOOLKIT_TEST_DSN", "")
	for ci, want := range map[string]string{"true": "fatal: ", "": "skip: "} {
		t.Setenv("CI", ci)
		for _, call := range []func(testing.TB){func(t testing.TB) { crudtest.DB(t) }, func(t testing.TB) { crudtest.DSN(t) }} {
			r := &recorder{}
			done := make(chan struct{})
			go func() { defer close(done); call(r) }()
			<-done
			assert.True(t, strings.HasPrefix(r.said, want+"QTOOLKIT_TEST_DSN"), r.said)
		}
	}
}
