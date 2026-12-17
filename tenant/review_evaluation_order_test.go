package tenant

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// Security review: the server may evaluate the caller's condition before the
// tenant's. With an index on title and none on (tenant_id, title) it tests the
// conditions on title on the index entry (index condition pushdown), for the rows
// of every tenant, and reads tenant_id afterwards.

type reviewIndexed struct {
	ID       int64
	TenantID int64  `gorm:"index"`
	Title    string `gorm:"size:100;index"`
}

// reviewIndexedRows has many rows of tenant 1, so that the index on title is the
// better one, and two of tenant 2.
func reviewIndexedRows(t *testing.T) *world {
	w := newWorld(t, "pool")
	must(t, w.g.AutoMigrate(&reviewIndexed{}))
	w.exec(t, "DELETE FROM review_indexeds")
	w.exec(t, "INSERT INTO review_indexeds (tenant_id, title) SELECT 1, CONCAT('own ', seq) FROM seq_1_to_500")
	w.exec(t, "INSERT INTO review_indexeds (tenant_id, title) VALUES (2, 'secret one'), (2, 'secret two')")
	w.exec(t, "ANALYZE TABLE review_indexeds")
	return w
}

// The fragment stores each title it sees in a user variable, and the next own row
// carries it out.
func TestReview_ConditionCopiesForeignRow(t *testing.T) {
	w := reviewIndexedRows(t)
	var got []reviewIndexed
	err := w.A.Select("id, @z AS title").Where("title > ? AND (@z := title) IS NOT NULL", "own 499").Find(&got).Error
	if s := fmt.Sprint(got); strings.Contains(s, "secret") {
		t.Errorf("tenant 1 read a title of tenant 2: %s, %v", s[max(0, len(s)-120):], err)
	}
}

// No row comes back, but whether the statement fails, or how long it takes, tells
// whether a guess about a foreign title is right: letter by letter, all of it.
func TestReview_ConditionIsAnOracle(t *testing.T) {
	w := reviewIndexedRows(t)
	ask := func(db *gorm.DB, guess, then string) (time.Duration, error) {
		var got []reviewIndexed
		start := time.Now()
		err := db.Where("title > ? AND IF(title LIKE ?, "+then+", 0) = 0", "secret", guess).Find(&got).Error
		return time.Since(start), err
	}
	t.Run("error", func(t *testing.T) {
		const overflow = "ASCII(title) + 9223372036854775807"
		_, right := ask(w.A, "secret o%", overflow)
		_, wrong := ask(w.A, "secret x%", overflow)
		if (right == nil) != (wrong == nil) {
			t.Errorf("tenant 1 can tell that tenant 2 has a title like 'secret o%%'\nright guess: %v\nwrong guess: %v", right, wrong)
		}
	})
	t.Run("time", func(t *testing.T) {
		right, _ := ask(w.A, "secret o%", "SLEEP(1)")
		wrong, _ := ask(w.A, "secret x%", "SLEEP(1)")
		if right-wrong > 800*time.Millisecond {
			t.Errorf("tenant 1 can tell that tenant 2 has a title like 'secret o%%'\nright guess: %v\nwrong guess: %v", right, wrong)
		}
	})
}
