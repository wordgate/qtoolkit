package tenant

import "testing"

// Security review: HAVING has no tenant condition of its own because WHERE has run
// before it. But the server moves a condition on a grouped column from HAVING to
// WHERE, and from there to the index, where it meets the rows of every tenant.
func TestReview_HavingIsAnOracle(t *testing.T) {
	w := reviewIndexedRows(t)
	ask := func(guess string) error {
		var got []reviewIndexed
		return w.A.Select("title").Where("title > ?", "secret").Group("title").
			Having("IF(title LIKE ?, ASCII(title) + 9223372036854775807, 0) = 0", guess).Find(&got).Error
	}
	right, wrong := ask("secret o%"), ask("secret x%")
	if (right == nil) != (wrong == nil) {
		t.Errorf("tenant 1 can tell that tenant 2 has a title like 'secret o%%'\nright guess: %v\nwrong guess: %v", right, wrong)
	}
}
