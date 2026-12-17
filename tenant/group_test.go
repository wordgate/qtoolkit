package tenant

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

// gorm puts a raw condition in parentheses if it finds " OR " in it, with spaces.
// An OR that is written in another way must not cancel the conditions next to it.
func TestCondition_IsOneGroup(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		named := map[string]any{"a": 0}
		for name, c := range map[string][]any{
			"spaces": {"id > ? OR id > ?", 0, 0}, "tab": {"id > ?\tOR\tid > ?", 0, 0}, "newline": {"id > ?\nor id > ?", 0, 0},
			"parentheses": {"(id > ?)OR(id > ?)", 0, 0}, "backticks": {"id > ? OR`id`> ?", 0, 0},
			"named": {"id > @a OR\tid > @a", named}, "named, newline": {"id > @a OR\nid > @a", named},
			"expression": {gorm.Expr("id > ?\tOR\tid > ?", 0, 0)},
		} {
			or := func(db *gorm.DB) *gorm.DB { return db.Where(c[0], c[1:]...) }
			var notes []Note
			if err := or(w.A).Find(&notes).Error; err != nil || len(notes) != 1 || notes[0].Body != "own note" {
				t.Errorf("%s, deleted rows: %+v, %v", name, notes, err)
			}
			for where, q := range map[string]*gorm.DB{
				"before": or(w.A.Where("title = ?", "own one")), "behind": or(w.A).Where("title = ?", "own one"),
				"in a group": w.A.Where(or(w.s.Where("title = ?", "own one"))).Where("id > ?", 0),
			} {
				var cs []Course
				if err := q.Order("id").Find(&cs).Error; err != nil || titles(cs) != "own one" {
					t.Errorf("%s, %s: %q, %v", name, where, titles(cs), err)
				}
			}
			var cs []Course
			if err := w.A.Not(c[0], c[1:]...).Find(&cs).Error; err != nil || len(cs) != 0 {
				t.Errorf("%s, not: %q, %v", name, titles(cs), err)
			}
		}
		var cs []Course
		err := w.A.Select("title").Group("title").Having("COUNT(*) = ?\tOR\tCOUNT(*) > ?", 1, 0).Having("MAX(title) = ?", "own one").Find(&cs).Error
		if err != nil || titles(cs) != "own one" {
			t.Errorf("having: %q, %v", titles(cs), err)
		}
		if err := w.A.Where("id = ? || id > ?", 0, 0).Find(&cs).Error; !errors.Is(err, ErrUnsafe) {
			t.Errorf("||: %v", err)
		}
	})
}
