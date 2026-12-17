package tenant

import (
	"context"
	"errors"
	"strings"
	"testing"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

type intTenant struct {
	ID       int64
	TenantID int64
}
type uintTenant struct {
	ID       int64
	TenantID uint64
}
type stringTenant struct {
	ID       int64
	TenantID string
}
type bytesTenant struct {
	ID       int64
	TenantID []byte
}

func (intTenant) TableName() string    { return "fits" }
func (uintTenant) TableName() string   { return "fits" }
func (stringTenant) TableName() string { return "fits" }
func (bytesTenant) TableName() string  { return "fits" }

func createAs[T any](db *gorm.DB) error { return db.Create(new(T)).Error }

// Without strict mode the server stores what is left of an id after it has been
// cut, clamped or converted for the column. That can be the id of someone else.
func TestGuard_TenantFitsTheColumn(t *testing.T) {
	g := open(t, func(c *driver.Config) { c.Params["sql_mode"] = "''" }, &gorm.Config{})
	big := strings.Repeat("x", 11)
	for _, c := range []struct {
		column string
		create func(*gorm.DB) error
		good   []any
		bad    []any
	}{
		{"TINYINT", createAs[intTenant], []any{127, -128}, []any{128, 1000, -129}},
		{"SMALLINT UNSIGNED", createAs[intTenant], []any{65535}, []any{65536, -1}},
		{"MEDIUMINT", createAs[intTenant], []any{1<<23 - 1}, []any{1 << 23}},
		{"INT", createAs[intTenant], []any{1<<31 - 1}, []any{1 << 31}},
		{"INT(5) UNSIGNED ZEROFILL", createAs[uintTenant], []any{1<<32 - 1}, []any{1 << 32}},
		{"BIGINT", createAs[uintTenant], []any{1<<63 - 1}, []any{uint64(1 << 63)}},
		{"BIGINT UNSIGNED", createAs[uintTenant], []any{uint64(1<<64 - 1)}, nil},
		{"VARCHAR(10)", createAs[stringTenant], []any{big[:10], "é", "a "}, []any{big, strings.Repeat("é", 6), "a\xff", "a\xffb"}},
		{"VARCHAR(10) CHARACTER SET latin1", createAs[stringTenant], []any{"abc"}, []any{"日", "é"}},
		{"CHAR(10)", createAs[stringTenant], []any{"a"}, []any{"a ", big}},
		{"TEXT", createAs[stringTenant], []any{big}, []any{"a\xff"}},
		{"VARBINARY(10)", createAs[bytesTenant], []any{"日", "a\xff"}, []any{big}},
		{"BINARY(4)", createAs[bytesTenant], []any{"abcd"}, []any{"abc", "abcde"}},
		{"INT", createAs[stringTenant], nil, []any{"1abc", "1"}},        // a number to the server, a text to Go
		{"VARCHAR(10)", createAs[intTenant], nil, []any{1}},             // equal to '1', '01' and '1abc'
		{"DECIMAL(5)", createAs[intTenant], nil, []any{1}},              // not a type for ids
		{"DOUBLE", createAs[intTenant], nil, []any{1<<53 + 1}},          // equal to its neighbours
		{"ENUM('a','b')", createAs[stringTenant], nil, []any{"c", "a"}}, // '' for what it does not know
	} {
		must(t, g.Exec("DROP TABLE IF EXISTS fits").Error)
		must(t, g.Exec("CREATE TABLE fits (id BIGINT AUTO_INCREMENT PRIMARY KEY, tenant_id "+c.column+" NOT NULL)").Error)
		s, err := Guard(g)
		must(t, err)
		rows := func() (n int64) {
			must(t, g.Raw("SELECT COUNT(*) FROM fits").Scan(&n).Error)
			return n
		}
		for _, id := range c.good {
			if err := c.create(s.WithContext(With(context.Background(), id))); err != nil {
				t.Errorf("%s, %v: %v", c.column, id, err)
			}
		}
		before := rows()
		for _, id := range c.bad {
			if err := c.create(s.WithContext(With(context.Background(), id))); !errors.Is(err, ErrNoTenant) {
				t.Errorf("%s, %v: err = %v, want ErrNoTenant", c.column, id, err)
			}
		}
		if n := rows(); n != before {
			t.Errorf("%s: %d rows of wrong tenants", c.column, n-before)
		}
	}
}

// A subquery under Bypass reads all tenants, so a guarded statement refuses it. A
// statement under Bypass is the caller's own business.
func TestGuard_BypassAndSubqueries(t *testing.T) {
	w := newWorld(t, "pool")
	all := w.s.WithContext(Bypass(context.Background(), "report"))
	w.refused(t, []attempt{
		{"under Bypass", where("id IN (?)", all.Model(&Course{}).Select("id"))},
		{"under Bypass, in the select list", find(func(db *gorm.DB) *gorm.DB {
			return db.Select("id, (?) AS title", all.Model(&Course{}).Select("title").Where("id = 3"))
		})},
		{"without a tenant", where("id IN (?)", w.s.Model(&Plain{}).Select("course_id"))},
		{"of another tenant, without one of its own", where("id IN (?)", w.B.Model(&Plain{}).Select("course_id"))},
		{"of another tenant, nested", where("id IN (?)", w.A.Model(&Lesson{}).Select("course_id").Where("id IN (?)", w.B.Model(&Lesson{}).Select("id")))},
	})
	var cs []Course
	err := all.Where("id IN (?)", w.B.Model(&Lesson{}).Select("course_id")).Find(&cs).Error
	if err != nil || titles(cs) != "secret one" {
		t.Errorf("guarded subquery under Bypass: %s, %v", titles(cs), err)
	}
	same := w.s.WithContext(With(context.Background(), "1"))
	if err := w.A.Where("id IN (?)", same.Model(&Lesson{}).Select("course_id")).Find(&cs).Error; err != nil || titles(cs) != "own one" {
		t.Errorf("same tenant, other context: %s, %v", titles(cs), err)
	}
}
