package tenant

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// Security review: in strict mode an UPDATE fails when a comparison has to convert a
// text that is not a number, and the error quotes the text. With a subquery the server
// plans the UPDATE as a join, reads the row with the given ID first and compares before
// it looks at tenant_id. The conditions here are plain comparisons with placeholders:
// no function, no literal.
func TestReview_UpdateErrorQuotesForeignRow(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		own := w.A.Session(&gorm.Session{}).Model(&Course{}).Select("id").Where("title >= ?", "")
		err := w.A.Session(&gorm.Session{}).Model(&Course{}).Where("title <> ? AND id = ? AND id IN (?)", 5, 3, own).
			Update("credits", 0).Error
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("tenant 1 read a title of tenant 2 in an error: %v", err)
		}
	})
}
