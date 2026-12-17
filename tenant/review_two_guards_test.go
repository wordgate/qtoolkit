package tenant

import (
	"context"
	"testing"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

// twoGuardsCourse is a table without a tenant in a second database. In the first one the
// table of this name has a tenant_id.
type twoGuardsCourse struct {
	ID    int64
	Title string
}

func (twoGuardsCourse) TableName() string { return "courses" }

// Security review: a service with two databases has two guards, and the marks of a
// subquery do not say which of them built it. The second guard has looked at its own
// table courses, found no tenant_id and wrote no condition. In a statement of the
// first one the same text reads the table courses of the first database, all tenants.
func TestReview_SubqueryOfAnotherGuard(t *testing.T) {
	w := newWorld(t, "pool")
	var name string
	must(t, w.g.Raw("SELECT DATABASE()").Scan(&name).Error)
	w.exec(t, "CREATE DATABASE IF NOT EXISTS `"+name+"_two`")
	t.Cleanup(func() { w.exec(t, "DROP DATABASE `"+name+"_two`") })
	w.exec(t, "CREATE TABLE IF NOT EXISTS `"+name+"_two`.courses (id BIGINT PRIMARY KEY, title VARCHAR(100))")
	g2 := open(t, func(c *driver.Config) { c.DBName = name + "_two" }, &gorm.Config{})
	s2, err := Guard(g2)
	must(t, err)

	other := s2.WithContext(With(context.Background(), int64(1))).Model(&twoGuardsCourse{}).Select("title").Where("id = ?", 3)
	w.refused(t, []attempt{
		{"select", find(func(db *gorm.DB) *gorm.DB { return db.Select("id, (?) AS title", other) })},
		{"where", where("EXISTS (?)", other)},
	})
}
