package tenant

import (
	"testing"

	"gorm.io/gorm"
)

// Security review: the marks of a subquery say that the guard built it, not for which
// tenant. One that was built with the context of tenant 2 (kept from the last round of
// a loop over tenants, or in a variable) is let into a statement of tenant 1. Only
// plain gorm calls are needed. A subquery built under Bypass is refused already.
func TestReview_SubqueryOfAnotherTenant(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		title := func() *gorm.DB { return w.B.Session(&gorm.Session{}).Model(&Course{}).Select("title").Limit(1) }
		w.refused(t, []attempt{
			{"select", find(func(db *gorm.DB) *gorm.DB { return db.Select("id, (?) AS title", title()) })},
			{"where", where("(?) LIKE ?", title(), "secret%")},
			{"set", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{ID: 1}).Update("title", gorm.Expr("(?)", w.B.Session(&gorm.Session{}).Model(&Lesson{}).Select("name").Limit(1)))
			})},
		})
	})
}
