package tenant

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The server tests conditions in the order it likes, also on rows of other
// tenants. What can fail, sleep or store a value there is refused.

// ranked has few rows of tenant 1 and many of tenant 2, so that the plan of a
// query on title depends on the titles of tenant 2.
type ranked struct {
	ID        int64
	TenantID  int64  `gorm:"index"`
	Title     string `gorm:"size:100;index"`
	Credits   int    `gorm:"index"`
	Price     string `gorm:"type:decimal(10,2)"`
	Token     string `gorm:"type:inet6"`
	CreatedAt time.Time
}

func rankedRows(t *testing.T) *world {
	w := newWorld(t, "pool")
	must(t, w.g.AutoMigrate(&ranked{}))
	for _, q := range []string{
		"DELETE FROM rankeds",
		"INSERT INTO rankeds (id, tenant_id, title, credits, price, created_at) SELECT seq, 1, CONCAT('own ', seq), seq, seq, '2026-01-01' FROM seq_1_to_20",
		"INSERT INTO rankeds (id, tenant_id, title, credits, price, created_at) SELECT 999 + seq, 2, CONCAT('secret one', IF(seq = 1, '', seq)), seq, seq, '2026-01-01' FROM seq_1_to_5000",
		"ANALYZE TABLE rankeds",
	} {
		w.exec(t, q)
	}
	return w
}

func TestCondition_Refused(t *testing.T) {
	w := newWorld(t, "pool")
	own := w.A.Model(&Lesson{}).Select("course_id")
	conds := map[string][]any{
		"function":                          {"ASCII(title) > ?", 5},
		"function without column":           {"SLEEP(?) = ?", 1, 0},
		"function, space":                   {"ASCII (title) > ?", 5},
		"function, quoted":                  {"`ASCII`(title) > ?", 5},
		"function on the right":             {"title = LOWER(?)", "x"},
		"function in a list":                {"title IN (?, LOWER(?))", "x", "y"},
		"function in between":               {"credits BETWEEN ? AND ASCII(title)", 5},
		"function in a tuple":               {"(id, ASCII(title)) IN ((?, ?))", 1, 2},
		"function in a pattern":             {"title LIKE CONCAT(?, title)", "x"},
		"function in an escape":             {"title LIKE ? ESCAPE CHAR(?)", "x", 33},
		"function after and":                {"id = ? AND (title = ? OR NOT ASCII(title) = ?)", 1, "x", 2},
		"function as a parameter":           {"title = ?", gorm.Expr("LOWER(?)", "x")},
		"aggregate":                         {"COUNT(id) > ? OR id = ?", 0, 1},
		"arithmetic":                        {"credits + ? > ?", 1, 2},
		"arithmetic as a parameter":         {"credits = ?", gorm.Expr("? + ?", 1, 2)},
		"negative column":                   {"-credits < ?", 1},
		"bits":                              {"credits & ? = ?", 1, 2},
		"division":                          {"credits DIV ? = ?", 1, 2},
		"variable":                          {"(@z := title) IS NOT NULL"},
		"read variable":                     {"title = @@version"},
		"regexp":                            {"title REGEXP ?", "a"},
		"rlike":                             {"title RLIKE ?", "a"},
		"match":                             {"MATCH (title) AGAINST (?)", "a"},
		"sounds like":                       {"title SOUNDS LIKE ?", "a"},
		"collate":                           {"title = ? COLLATE utf8mb4_bin", "a"},
		"binary":                            {"BINARY title = ?", "a"},
		"cast":                              {"CAST(title AS INT) = ?", 1},
		"interval":                          {"created_at > ? - INTERVAL ? DAY", 1, 2},
		"case":                              {"CASE WHEN title = ? THEN ? ELSE ? END", "x", 1, 0},
		"typed literal":                     {"title = DATE ?", "2026-01-01"},
		"or as bars":                        {"id = ? || id = ?", 1, 2},
		"and as ampersands":                 {"id = ? && id = ?", 1, 2},
		"xor":                               {"id = ? XOR id = ?", 1, 2},
		"exclamation mark":                  {"!id = ?", 1},
		"number":                            {"id = 1"},
		"number alone":                      {"(1)"},
		"is true":                           {"title IS TRUE"},
		"column alone":                      {"title"},
		"not a column alone":                {"NOT title"},
		"parameter alone":                   {"?", 1},
		"chain":                             {"title = ? = ?", "x", 5},
		"unknown word":                      {"nothing = ?", 1},
		"word that is a function":           {"CURRENT_USER = ?", "x"},
		"column of another model":           {"course_id = ?", 1},
		"column of another table":           {"lessons.id = ?", 1},
		"column of another schema":          {"mysql.courses.id = ?", 1},
		"too many dots":                     {"a.b.courses.id = ?", 1},
		"unfinished":                        {"id = ? AND", 1},
		"unfinished list":                   {"id IN ()"},
		"two conditions":                    {"id = ? id = ?", 1, 2},
		"subquery, function":                {"credits IN (?)", w.A.Model(&Course{}).Select("ASCII(title)")},
		"subquery, variable":                {"title IN (?)", w.A.Model(&Course{}).Select("@z := title")},
		"subquery, aggregate of a function": {"credits IN (?)", w.A.Model(&Course{}).Select("MAX(ASCII(title))").Group("title")},
		"subquery, second column":           {"(id, credits) IN (?)", w.A.Model(&Course{}).Select("id, ASCII(title)")},
		"subquery, renamed":                 {"credits IN (?)", w.A.Model(&Course{}).Select("ASCII(title) AS credits")},
		"subquery, one value":               {"id = (?)", w.A.Model(&Course{}).Select("id")}, // fails with two rows
		"subquery, one value, maximum":      {"credits >= (?)", w.A.Model(&Course{}).Select("MAX(credits)")},
		"subquery in a list":                {"id IN (?, (?))", 1, w.A.Model(&Course{}).Select("id")},
		"subquery in a row":                 {"(id, (?)) IN ((?, ?))", w.A.Model(&Course{}).Select("id"), 1, 2},
		"subquery in between":               {"id BETWEEN ? AND (?)", 1, w.A.Model(&Course{}).Select("id")},
		"exists, function":                  {"EXISTS (?)", w.A.Model(&Course{}).Select("ASCII(title)")},
		"subquery, where":                   {"id IN (?)", w.A.Model(&Lesson{}).Select("course_id").Where("ASCII(name) > ?", 0)},
		"subquery, having":                  {"id IN (?)", w.A.Model(&Lesson{}).Select("course_id").Group("course_id").Having("ASCII(name) > ?", 0)},
		"correlated":                        {"EXISTS (?)", w.A.Model(&Lesson{}).Where("lessons.course_id = courses.id")},
		"correlated, bare":                  {"EXISTS (?)", w.A.Model(&Lesson{}).Where("title = ?", "x")},
		"function beside a subquery":        {"id IN (?) AND ASCII(title) > ?", own, 0},
	}
	var cases []attempt
	for name, c := range conds {
		query := c[0].(string)
		cases = append(cases,
			attempt{name + "/find", where(query, c[1:]...)},
			attempt{name + "/not", find(func(db *gorm.DB) *gorm.DB { return db.Not(query, c[1:]...) })},
			attempt{name + "/or", find(func(db *gorm.DB) *gorm.DB { return db.Where("id = ?", 1).Or(query, c[1:]...) })},
			attempt{name + "/update", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{}).Where(query, c[1:]...).Update("credits", 1)
			})},
			attempt{name + "/delete", write(func(db *gorm.DB) *gorm.DB { return db.Where(query, c[1:]...).Delete(&Course{}) })},
			attempt{name + "/having", find(func(db *gorm.DB) *gorm.DB {
				return db.Select("title").Group("title").Having(query, c[1:]...)
			})},
		)
	}
	// A model without a tenant can have a subquery on one with a tenant, and the
	// server can then test its conditions on the inner table.
	cases = append(cases, attempt{"model without a tenant", write(func(db *gorm.DB) *gorm.DB {
		return db.Where("name IN (?) AND ASCII(name) > ?", w.A.Model(&Course{}).Select("title"), 5).Find(&[]Plain{})
	})})
	w.refused(t, cases)
}

func TestCondition_Having(t *testing.T) {
	w := newWorld(t, "pool")
	having := func(query string, args ...any) func(*gorm.DB) (any, error) {
		return find(func(db *gorm.DB) *gorm.DB {
			return db.Select("title, ASCII(title) AS x").Group("title").Having(query, args...)
		})
	}
	w.refused(t, []attempt{
		{"column", having("title = ?", "x")},
		{"alias", having("x = ?", 5)},
		{"quoted alias", having("`x` = ?", 5)},
		{"aggregate of a function", having("MAX(ASCII(title)) = ?", 5)},
		{"aggregate of a parameter", having("MAX(?) = ?", 5, 5)},
		{"aggregate of an alias", having("MAX(x) = ?", 5)},
		{"other aggregate", having("GROUP_CONCAT(title) = ?", "x")},
		{"column in a tuple", having("(COUNT(id), title) = (?, ?)", 1, "x")},
		{"behind an aggregate", having("COUNT(id) > ? OR title = ?", 1, "x")},
		{"subquery", having("MAX(id) IN (?)", w.A.Model(&Course{}).Select("id"))}, // 10.6 answers it wrongly
		{"exists", having("EXISTS (?)", w.A.Model(&Course{}).Select("id"))},
		{"without a group", find(func(db *gorm.DB) *gorm.DB { return db.Having("title = ?", "x") })},
		{"in the group", find(func(db *gorm.DB) *gorm.DB { return db.Select("title").Group("title HAVING title <> ASCII(title)") })},
		{"as a clause", find(func(db *gorm.DB) *gorm.DB {
			db = db.Select("title").Group("title")
			db.Statement.Clauses["GROUP BY"] = clause.Clause{Name: "GROUP BY", Expression: clause.GroupBy{Columns: []clause.Column{{Name: "title"}}}, AfterExpression: raw("HAVING ASCII(title) > 5")}
			return db
		})},
	})
	for _, c := range [][]any{
		{"COUNT(*) = ?", 1}, {"count(id) = ?", 1}, {"COUNT(DISTINCT title) = ?", 1}, {"SUM(credits) > ? AND (MIN(id) >= ? OR AVG(`courses`.`credits`) < ?)", 0, 0, 0},
		{"MAX(title) LIKE ?", "own%"}, {"MAX(credits) BETWEEN MIN(credits) AND ?", 99}, {"MAX(title) IS NOT NULL"}, {"COUNT(*) IN (?)", []int{1, 2}},
	} {
		var cs []Course
		if err := w.A.Select("title").Group("title").Having(c[0], c[1:]...).Order("title").Find(&cs).Error; err != nil || titles(cs) != "own one,own two" {
			t.Errorf("%v: %s, %v", c[0], titles(cs), err)
		}
	}
}

func TestCondition_Allowed(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		for _, c := range [][]any{
			{"id = ? OR id <=> ?", 1, 2}, {"id < ? AND id <> ? AND id != ? AND id <= ? AND id >= ? AND id > ?", 9, 8, 7, 6, 1, 0},
			{"id IN (?,?)", 1, 2}, {"id NOT IN (?)", []int{3}}, {"id BETWEEN ? AND ? AND title <> ?", 1, 2, ""}, {"id NOT BETWEEN ? AND ?", 5, 6},
			{"title LIKE ?", "own%"}, {"title NOT LIKE ? ESCAPE ?", "!%", "!"}, {"title IS NOT NULL"}, {"NOT title IS NULL"}, {"NOT (title IS NULL)"},
			{"TRUE"}, {"NOT FALSE"}, {"((TRUE) AND (id) = (?)) OR id = ?", 1, 2}, {"? = id OR ? = `id`", 1, 2}, {"courses.id > ? AND `courses` . `id` > ?", 0, 0},
			{"ID > ?", 0}, {"title >= title"}, {"(id, title) IN ((?, ?), (?, ?))", 1, "own one", 2, "own two"}, {"(id, credits) >= (?, ?)", 1, 0},
			{"id\n>\t?", 0}, {"title <> ?", 5},
			{"id IN (?) OR credits IN (?)", w.A.Model(&Lesson{}).Select("course_id"), w.A.Model(&Course{}).Select("MAX(credits)")},
			{"EXISTS (?) AND NOT EXISTS (?)", w.A.Model(&Lesson{}), w.A.Model(&Lesson{}).Where("id = ?", 2)},
			{"(id, title) IN (?)", w.A.Model(&Course{}).Select("`courses`.`id`", "title")}, {"id IN (?)", w.A.Model(&Course{}).Distinct("id")},
			{"credits IN (?)", w.A.Model(&Course{}).Select("MAX(credits)").Group("title").Having("COUNT(*) > ?", 0).Order("title")},
		} {
			var cs []Course
			if err := w.A.Where(c[0], c[1:]...).Order("id").Find(&cs).Error; err != nil || titles(cs) != "own one,own two" {
				t.Errorf("%v: %s, %v", c[0], titles(cs), err)
			}
		}
	})
}

// Whatever runs in strict mode turns a text that does not convert into an error,
// also within a subquery.
func TestWrite_RefusesSubqueries(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		sub := func() *gorm.DB { return w.A.Model(&Course{}).Select("id").Where("title <> ? AND id = ?", 5, 3) }
		w.refused(t, []attempt{
			{"update where", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{}).Where("id IN (?)", sub()).Update("credits", 1)
			})},
			{"delete where", write(func(db *gorm.DB) *gorm.DB { return db.Where("id IN (?)", sub()).Delete(&Course{}) })},
			{"soft delete where", write(func(db *gorm.DB) *gorm.DB { return db.Where("id IN (?)", sub()).Delete(&Note{}) })},
			{"update set", write(func(db *gorm.DB) *gorm.DB { return db.Model(&Course{ID: 1}).Update("credits", sub().Limit(1)) })},
			{"update set, in an expression", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{ID: 1}).Update("credits", gorm.Expr("? IN (?)", 5, sub()))
			})},
			{"update order", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{}).Where("id = ?", 1).Clauses(clause.OrderBy{Expression: raw("(?)", sub())}).Update("credits", 1)
			})},
			{"insert", write(func(db *gorm.DB) *gorm.DB {
				computed = raw("(?)", sub().Limit(1))
				return db.Create(&computedCourse{})
			})},
			{"model without a tenant", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Plain{ID: 1}).Update("course_id", sub().Limit(1))
			})},
		})
	})
}

// A fragment must not add a clause of its own. LIMIT ROWS EXAMINED stops after so
// many index entries, whoever owns them.
func TestFragment_AddsNoClause(t *testing.T) {
	w := newWorld(t, "pool")
	var cases []attempt
	for _, tail := range []string{
		"LIMIT ROWS EXAMINED 3", "LIMIT 1 ROWS EXAMINED 3", "limit 1", "ROWS EXAMINED 3", "OFFSET 1 ROWS", "FETCH FIRST 1 ROWS ONLY", "PROCEDURE ANALYSE()",
		"INTO @x", "INTO OUTFILE ?", "FOR UPDATE", "LOCK IN SHARE MODE", "HAVING ASCII(title) > 5", "ORDER BY title", "WITH ROLLUP",
		"UNION ALL (SELECT 1)", "WINDOW w AS (ORDER BY id)", "DESC LIMIT ROWS EXAMINED 3", "IS NULL LIMIT ROWS EXAMINED 3", "+ 1 LIMIT ROWS EXAMINED 3", "= ? LIMIT ROWS EXAMINED 3",
	} {
		var vars []any
		if strings.Contains(tail, "?") {
			vars = []any{1}
		}
		cases = append(cases,
			attempt{"order " + tail, find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.OrderBy{Expression: raw("title "+tail, vars...)})
			})},
			attempt{"order quoted " + tail, find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.OrderBy{Expression: raw("`title`"+tail, vars...)})
			})},
			attempt{"order function " + tail, find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.OrderBy{Expression: raw("ASCII(title)"+tail, vars...)})
			})},
			attempt{"group " + tail, find(func(db *gorm.DB) *gorm.DB { return db.Select("title").Group("title " + tail) })},
		)
	}
	// Where a value ends is not where it seems to: 1. and 1.e1 are numbers, also
	// after the driver has put 1 in place of ?, escape can be a column, and the
	// server takes \v and \f for spaces and \N for NULL.
	for _, end := range []string{"1. ", "1.e1", ".5e1", "1e+1", "?. ", "?.e1", "?e1", "escape ", "courses.mod ", "title\v", "title\f", "title\x00", `\N`, "`(` ", "{x "} {
		var vars []any
		if strings.Contains(end, "?") {
			vars = []any{1}
		}
		cases = append(cases,
			attempt{fmt.Sprintf("order %q", end), find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.OrderBy{Expression: raw("id, "+end+"LIMIT 1", vars...)})
			})},
		)
		if len(vars) == 0 { // Group takes no parameters
			cases = append(cases, attempt{fmt.Sprintf("group %q", end), find(func(db *gorm.DB) *gorm.DB {
				return db.Select("title").Group("title, " + end + "HAVING (ASCII(title) > 5)")
			})})
		}
	}
	after := func(name, text string) func(*gorm.DB) (any, error) {
		return find(func(db *gorm.DB) *gorm.DB {
			db = db.Order("title").Limit(5).Clauses(clause.Locking{Strength: "UPDATE"})
			c := db.Statement.Clauses[name]
			c.AfterExpression = raw(text)
			db.Statement.Clauses[name] = c
			return db
		})
	}
	w.refused(t, append(cases,
		attempt{"behind limit", after("LIMIT", "ROWS EXAMINED 3")},
		attempt{"behind order", after("ORDER BY", "LIMIT ROWS EXAMINED 3")},
		attempt{"behind for update", after("FOR", "INTO @x")},
	))
}

func TestFragment_Allowed(t *testing.T) {
	w := newWorld(t, "pool")
	must(t, w.g.AutoMigrate(&worded{}))
	w.exec(t, "DELETE FROM wordeds")
	must(t, w.A.Create(&[]worded{{Limit: 2, Having: 1}, {Limit: 1, Having: 2}}).Error)
	for _, o := range []string{"`limit`", "`wordeds`.`limit` DESC, `having`", "`having`"} {
		var got []worded
		err := w.A.Where("`limit` > ? AND wordeds.`having` > ?", 0, 0).Order(o).Limit(1).Offset(1).Find(&got).Error
		if err != nil || len(got) != 1 || got[0].ID == 0 {
			t.Errorf("%s: %+v, %v", o, got, err)
		}
	}
	for _, o := range []string{
		"title", "title ASC, id DESC", "credits DESC", "credits % 20", "credits * -1 DESC", "LOWER(title) DESC",
		"CASE WHEN credits > 10 THEN 1 ELSE 2 END DESC", "title IS NULL, id", "title LIKE ?", "id IN (1, 2) DESC", "title COLLATE utf8mb4_bin",
		"SUM(credits) OVER (ORDER BY id)", "x DESC", "id BETWEEN 1 AND 2 AND NOT credits DIV 10 = 1",
	} {
		var vars []any
		if strings.Contains(o, "?") {
			vars = []any{"own%"}
		}
		var cs []Course
		if err := w.A.Select("*, ASCII(title) AS x").Clauses(clause.OrderBy{Expression: raw(o, vars...)}).Find(&cs).Error; err != nil || len(cs) != 2 {
			t.Errorf("%s: %d rows, %v", o, len(cs), err)
		}
	}
	var cs []Course
	must(t, w.A.Select("ASCII(title) AS x, COUNT(*) AS n").Group("x").Having("COUNT(*) > ?", 1).Order("n DESC").Limit(1).Find(&cs).Error)
	must(t, w.A.Select("MAX(title) AS title").Group("ASCII(title)").Find(&cs).Error)
	if titles(cs) != "own two" {
		t.Errorf("group by a function: %s", titles(cs))
	}
	for _, l := range []clause.Locking{{Strength: "UPDATE", Options: "NOWAIT"}, {Strength: "UPDATE", Options: "SKIP LOCKED"}, {Strength: "SHARE"}} {
		must(t, w.A.Clauses(l).Limit(1).Find(&cs).Error)
	}
}

type worded struct {
	ID       int64
	TenantID int64
	Limit    int
	Having   int
}

func TestWrite_ComparesWithTheColumnsType(t *testing.T) {
	w := rankedRows(t)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	refused := [][]any{
		{"title <> ?", 5}, {"title <> ?", 5.5}, {"title <> ?", true}, {"title <> ?", day}, {"title <> ?", &day}, {"? <> title", uint8(5)}, {"title <> TRUE"},
		{"title IN (?)", []int{5, 6}}, {"title IN (?, ?)", "x", 6}, {"title NOT IN (?)", []any{"x", 6}}, {"title BETWEEN ? AND ?", "a", 6}, {"? BETWEEN title AND ?", 5, "x"},
		{"title LIKE ?", 5}, {"(id, title) IN (?)", [][]any{{1, 5}}}, {"(title, id) = (?, ?)", 5, 1},
		{"title <> credits"}, {"title = created_at"}, {"credits = created_at"}, {"title <> price"}, {"title = token"},
		{"credits <> ?", "abc"}, {"credits <> ?", []byte("5abc")}, {"credits <> ?", ""}, {"credits <> ?", day}, {"credits IN (?)", []string{"5", "x"}}, {"price > ?", "abc"}, {"id > ?", "0x10"}, {"credits > ?", "inf"},
		{"created_at > ?", "abc"}, {"created_at > ?", "2026-13-45"}, {"created_at > ?", 5}, {"created_at > ?", "2026-01-01x"},
		{"token <> ?", "abc"}, {"token <> ?", 5}, {"token = title"},
		{"title <> ? AND id = ?", nullInt{5}, 1},
	}
	var cases []attempt
	for _, c := range refused {
		cases = append(cases,
			attempt{fmt.Sprint("update ", c), write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&ranked{}).Where(c[0], c[1:]...).Update("credits", gorm.Expr("credits"))
			})},
			attempt{fmt.Sprint("delete ", c), write(func(db *gorm.DB) *gorm.DB { return db.Where(c[0], c[1:]...).Delete(&ranked{}) })},
		)
	}
	w.refused(t, cases)
	for _, c := range [][]any{
		{"title <> ?", "5"}, {"title <> ?", []byte("x")}, {"title IN (?)", []string{"a", "b"}}, {"title LIKE ?", "%x"}, {"title <=> ?", nil}, {"title = title"},
		{"credits <> ?", 5}, {"credits <> ?", "5"}, {"credits > ?", " -5.5 "}, {"credits > ?", int64(5)}, {"credits > ?", 5.5}, {"credits > price"}, {"credits = TRUE"}, {"id IN (?)", []string{"5", "6"}},
		{"price > ?", "5.50"}, {"price > ?", 5}, {"price > ?", nullInt{5}},
		{"created_at > ?", day}, {"created_at > ?", &day}, {"created_at > ?", "2026-01-01"}, {"created_at > ?", "2026-01-01 10:00:00.123"}, {"created_at <= created_at"}, {"created_at > ?", gorm.DeletedAt{Time: day, Valid: true}},
		{"token IS NULL"}, {"token <=> token"}, {"token = ?", nil},
		{"(id, title) IN (?)", [][]any{{1, "x"}}},
	} {
		if err := w.A.Model(&ranked{}).Where(c[0], c[1:]...).Update("credits", gorm.Expr("credits")).Error; err != nil {
			t.Errorf("update %v: %v", c, err)
		}
		if err := w.A.Where(c[0], c[1:]...).Where("id < ?", 0).Delete(&ranked{}).Error; err != nil {
			t.Errorf("delete %v: %v", c, err)
		}
	}
	// Reading gives warnings only.
	must(t, w.A.Where("title <> ? AND credits <> ?", 5, "abc").Find(&[]ranked{}).Error)
}

// computed is what a computedInt stores.
var computed clause.Expr

type computedInt int

func (computedInt) GormValue(context.Context, *gorm.DB) clause.Expr { return computed }

type computedCourse struct {
	ID       int64
	TenantID int64
	Credits  computedInt
}

type computedRanked computedCourse

func (computedCourse) TableName() string { return "courses" }
func (computedRanked) TableName() string { return "rankeds" }

// nullInt is a number that reaches the driver through Value.
type nullInt struct{ n int64 }

func (n nullInt) Value() (driver.Value, error) { return n.n, nil }

// oracle asks with a right and with a wrong guess about a title of tenant 2. Both
// answers must be the same. It reports whether the statement was allowed.
func oracle(t *testing.T, ask func(guess string) (any, error)) bool {
	t.Helper()
	start := time.Now()
	right, rightErr := ask("secret o%")
	middle := time.Now()
	wrong, wrongErr := ask("secret x%")
	tookRight, tookWrong := middle.Sub(start), time.Since(middle)
	if fmt.Sprint(right) != fmt.Sprint(wrong) || (rightErr == nil) != (wrongErr == nil) || tookRight-tookWrong > 200*time.Millisecond {
		t.Errorf("the answers differ\nright guess: %v, %v, %v\nwrong guess: %v, %v, %v", right, rightErr, tookRight, wrong, wrongErr, tookWrong)
	}
	if strings.Contains(fmt.Sprint(right, rightErr), "secret") {
		t.Errorf("read tenant 2: %v, %v", right, rightErr)
	}
	if rightErr != nil && !errors.Is(rightErr, ErrUnsafe) {
		t.Errorf("failed: %v", rightErr)
	}
	return rightErr == nil
}

// The leaks found with the first design, each as its own statement.
func TestOracle_Closed(t *testing.T) {
	w := rankedRows(t)
	get := func(q *gorm.DB) (any, error) {
		var got []int64
		err := q.Pluck("id", &got).Error
		return got, err
	}
	guessed := func(guess string) *gorm.DB {
		return w.A.Model(&ranked{}).Where("title <> ? AND title LIKE ?", 5, guess)
	}
	for name, ask := range map[string]func(guess string) (any, error){
		"subquery in SET": func(guess string) (any, error) {
			return nil, w.A.Model(&ranked{ID: 1}).Update("credits", guessed(guess).Select("id").Limit(1)).Error
		},
		"subquery in an insert": func(guess string) (any, error) {
			computed = raw("(?)", guessed(guess).Select("id").Limit(1))
			return nil, w.A.Create(&computedRanked{}).Error
		},
		"subquery in an update": func(guess string) (any, error) {
			return nil, w.A.Model(&ranked{}).Where("id IN (?)", guessed(guess).Select("id")).Update("credits", 1).Error
		},
		"function in the select list of a subquery": func(guess string) (any, error) {
			var got []int64
			err := w.A.Model(&ranked{}).Select("5 IN (?)", w.A.Model(&ranked{}).Select("ASCII(title) + 9223372036854775807").Where("title LIKE ?", guess)).Limit(1).Scan(&got).Error
			return got, err
		},
		"examined rows": func(guess string) (any, error) {
			return get(w.A.Model(&ranked{}).Where("title LIKE ? OR title = ?", guess, "own 5").Order("title DESC LIMIT ROWS EXAMINED 3"))
		},
		"text against a date, by the plan": func(guess string) (any, error) {
			return nil, w.A.Model(&ranked{}).Where("title = created_at AND title LIKE ?", guess).Update("credits", 1).Error
		},
		"text against a number, by the plan": func(guess string) (any, error) {
			return nil, w.A.Model(&ranked{}).Where("title <> ? AND title LIKE ?", 5, guess).Update("credits", 1).Error
		},
		"number against a text, by the plan": func(guess string) (any, error) {
			return nil, w.A.Model(&ranked{}).Where("credits <> ? AND title LIKE ?", "abc", guess).Update("credits", 1).Error
		},
	} {
		t.Run(name, func(t *testing.T) {
			if oracle(t, ask) {
				t.Error("not refused")
			}
		})
	}
}

// Functions stay where the server runs them on rows that have passed WHERE. Each
// statement has to succeed, and to take no longer for the right guess.
func TestOracle_FunctionsOnOwnRowsOnly(t *testing.T) {
	w := rankedRows(t)
	for _, f := range []string{"ASCII(title) + 9223372036854775807", "SLEEP(0.3 + 0 * ASCII(title))"} {
		for name, q := range map[string]func(db *gorm.DB) *gorm.DB{
			"select":   func(db *gorm.DB) *gorm.DB { return db.Select(f + " AS x").Find(&[]map[string]any{}) },
			"distinct": func(db *gorm.DB) *gorm.DB { return db.Distinct(f + " AS x").Find(&[]map[string]any{}) },
			"aggregate": func(db *gorm.DB) *gorm.DB {
				return db.Select("title, MAX(" + f + ") AS x").Group("title").Find(&[]map[string]any{})
			},
			"order": func(db *gorm.DB) *gorm.DB { return db.Order(f).Limit(1).Find(&[]ranked{}) },
			"group": func(db *gorm.DB) *gorm.DB { return db.Select("COUNT(*) AS x").Group(f).Find(&[]map[string]any{}) },
			"group, having": func(db *gorm.DB) *gorm.DB {
				return db.Select("COUNT(*) AS x").Group(f).Having("COUNT(*) > ?", 0).Find(&[]map[string]any{})
			},
			"set":             func(db *gorm.DB) *gorm.DB { return db.Update("credits", gorm.Expr(f)) },
			"order of update": func(db *gorm.DB) *gorm.DB { return db.Order(f).Limit(1).Update("credits", 1) },
			"order of delete": func(db *gorm.DB) *gorm.DB { return db.Order(f).Limit(1).Delete(&ranked{}) },
			"in a subquery's order": func(db *gorm.DB) *gorm.DB {
				return w.A.Model(&ranked{}).Where("credits IN (?)", db.Select("credits").Order(f)).Find(&[]ranked{})
			},
			"in a subquery's group": func(db *gorm.DB) *gorm.DB {
				return w.A.Model(&ranked{}).Where("credits IN (?)", db.Select("MAX(credits)").Group(f)).Find(&[]ranked{})
			},
		} {
			t.Run(name+" "+f[:5], func(t *testing.T) {
				if !oracle(t, func(guess string) (any, error) {
					return nil, q(w.A.Model(&ranked{}).Where("title LIKE ?", guess)).Error
				}) {
					t.Error("refused")
				}
			})
		}
	}
}

var anyComment = regexp.MustCompile(`/\*.*?\*/ ?`)

// The queries of crud keep their text, and with it their index.
func TestGuard_KeepsIndexes(t *testing.T) {
	w := rankedRows(t)
	w.exec(t, "INSERT INTO rankeds (tenant_id, title, credits, price, created_at) SELECT 3 + seq % 50, CONCAT('more ', seq), seq, seq, '2026-01-01' FROM seq_1_to_5000")
	w.exec(t, "ANALYZE TABLE rankeds")
	var version string
	must(t, w.g.Raw("SELECT VERSION()").Scan(&version).Error)
	byVersion := func(v10, v11 string) string { // they choose differently, for the same statement
		if strings.HasPrefix(version, "10.") {
			return v10
		}
		return v11
	}
	const own = " FROM `rankeds` WHERE `rankeds`.`tenant_id` = 1"
	for name, c := range map[string]struct {
		q         func(db *gorm.DB) *gorm.DB
		sql, keys string
	}{
		"by id": {func(db *gorm.DB) *gorm.DB {
			return db.Where(clause.Eq{Column: clause.PrimaryColumn, Value: 5}).Take(&ranked{})
		}, "SELECT *" + own + " AND (`rankeds`.`id` = 5) LIMIT 1", "PRIMARY"},
		"filter": {func(db *gorm.DB) *gorm.DB {
			return db.Where(clause.Eq{Column: "title", Value: "own 5"}).Find(&[]ranked{})
		}, "SELECT *" + own + " AND (`title` = 'own 5')", byVersion("idx_rankeds_title|idx_rankeds_tenant_id", "idx_rankeds_title")},
		"search": {func(db *gorm.DB) *gorm.DB {
			return db.Where(raw("(? LIKE ? ESCAPE ?)", clause.Column{Name: "title"}, "%5%", "!")).Find(&[]ranked{})
		}, "SELECT *" + own + " AND ((`title` LIKE '%5%' ESCAPE '!'))", "idx_rankeds_tenant_id"},
		"sorted": {func(db *gorm.DB) *gorm.DB { return db.Order("credits DESC, id").Limit(10).Find(&[]ranked{}) }, "SELECT *" + own + " ORDER BY credits DESC, id LIMIT 10", "idx_rankeds_tenant_id"},
		"count":  {func(db *gorm.DB) *gorm.DB { return db.Model(&ranked{}).Count(new(int64)) }, "SELECT count(*)" + own, "idx_rankeds_tenant_id"},
		"update": {func(db *gorm.DB) *gorm.DB { return db.Model(&ranked{ID: 5}).UpdateColumn("credits", 1) }, "UPDATE `rankeds` SET `credits`=1 WHERE `rankeds`.`tenant_id` = 1 AND (`id` = 5)", byVersion("idx_rankeds_tenant_id", "PRIMARY")},
	} {
		sql := w.A.ToSQL(c.q)
		if sql = strings.TrimSpace(anyComment.ReplaceAllString(sql, "")); sql != c.sql {
			t.Errorf("%s:\n got %s\nwant %s", name, sql, c.sql)
		}
		var plan []struct{ Key string }
		must(t, w.g.Raw("EXPLAIN "+c.sql).Scan(&plan).Error)
		if len(plan) != 1 || plan[0].Key != c.keys {
			t.Errorf("%s: uses %+v, want %s", name, plan, c.keys)
		}
		t.Logf("%s: %+v", name, plan)
	}
}
