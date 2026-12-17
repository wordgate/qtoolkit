package tenant

import (
	"testing"

	"gorm.io/gorm"
)

// Security review: gorm accepts a table name that is quoted already, and some code
// writes it that way. The guard looks the name up with its backticks, finds no such
// table, takes the model for one without a tenant and lets every statement through.

type reviewQuoted struct {
	ID    int64
	Title string
}

func (reviewQuoted) TableName() string { return "`courses`" }

func TestReview_QuotedTableName(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		w.refused(t, []attempt{
			{"find", func(db *gorm.DB) (any, error) {
				var out []reviewQuoted
				err := db.Find(&out).Error
				return out, err
			}},
			{"update", write(func(db *gorm.DB) *gorm.DB { return db.Model(&reviewQuoted{ID: 3}).Update("title", "stolen") })},
			{"delete", write(func(db *gorm.DB) *gorm.DB { return db.Delete(&reviewQuoted{ID: 3}) })},
		})
	})
}
