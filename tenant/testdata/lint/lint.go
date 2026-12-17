// Package lint has calls that tenant.Lint must report, marked "want", and calls
// that it must not.
package lint

import (
	"context"
	"database/sql"

	"gorm.io/gorm"

	"github.com/wordgate/qtoolkit/tenant"
)

type repo struct{ *gorm.DB }

type other struct{}

func (other) Raw(string) {}

func direct(db *gorm.DB) {
	db.Raw("SELECT 1")          // want
	db.Where("1 = 1").Exec("x") // want
}

func embedded(r repo) {
	r.Exec("x") // want
}

func value(db *gorm.DB) func(string, ...any) *gorm.DB {
	return db.Raw // want
}

func expression(db *gorm.DB) {
	(*gorm.DB).Exec(db, "x") // want
}

func generic(db *gorm.DB) {
	gorm.G[other](db).Raw("SELECT 1")                     // want
	_ = gorm.G[other](db).Exec(context.Background(), "x") // want
}

func closure(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec("x").Error // want
	})
}

var variable = func(db *gorm.DB) { db.Exec("x") } // want

func migration(db *gorm.DB) error {
	db = db.WithContext(tenant.Bypass(context.Background(), "backfill"))
	return db.Transaction(func(tx *gorm.DB) error { return tx.Exec("x").Error })
}

func unrelated(db *sql.DB, o other, g *gorm.DB) {
	_ = g.Callback().Raw() // the callbacks, runs nothing
	_, _ = db.Exec("x")
	o.Raw("x")
}
