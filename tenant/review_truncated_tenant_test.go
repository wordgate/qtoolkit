package tenant

import (
	"context"
	"testing"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

// Security review: without strict mode the server cuts a text that is too long for
// its column. The README promises ErrNoTenant for a tenant "that does not fit the
// column", but the guard compares with the Go field only, which has no length.

type reviewNarrow struct {
	ID       int64
	TenantID string `gorm:"size:4"`
	Title    string `gorm:"size:20"`
}

func TestReview_TruncatedTenant(t *testing.T) {
	g := open(t, func(c *driver.Config) { c.Params["sql_mode"] = "''" }, &gorm.Config{})
	must(t, g.AutoMigrate(&reviewNarrow{}))
	must(t, g.Exec("DELETE FROM review_narrows").Error)
	s, err := Guard(g)
	must(t, err)
	err = s.WithContext(With(context.Background(), "acme-2")).Create(&reviewNarrow{Title: "planted"}).Error
	var got []reviewNarrow
	must(t, s.WithContext(With(context.Background(), "acme")).Find(&got).Error)
	if len(got) != 0 {
		t.Errorf("tenant acme-2 created a row of tenant acme: %+v, %v", got, err)
	}
}
