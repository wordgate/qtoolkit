package tenant

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Ways to read or change the rows of another tenant, or a table the guard cannot
// scope. Each one worked against a guard that only adds its condition.

type rawCondition string

func (r rawCondition) Build(b clause.Builder) { b.WriteString(string(r)) }

type rawValue string

func (r rawValue) GormValue(context.Context, *gorm.DB) clause.Expr {
	return clause.Expr{SQL: string(r)}
}

func raw(sql string, vars ...any) clause.Expr { return clause.Expr{SQL: sql, Vars: vars} }

func TestGuard_RefusesForeignSelect(t *testing.T) {
	const foreign = "(SELECT name FROM lessons WHERE tenant_id = 2 LIMIT 1)"
	eachMode(t, func(t *testing.T, w *world) {
		shared := w.g.Table("lessons").Select("name").Where("tenant_id = 2").Limit(1)
		cases := []attempt{
			{"where", where("EXISTS (SELECT 1 FROM lessons WHERE tenant_id = 2)")},
			{"where expression", where(raw("EXISTS (SELECT 1 FROM lessons WHERE tenant_id = 2)"))},
			{"mixed case", where("EXISTS (SeLeCt 1 FROM lessons WHERE tenant_id = 2)")},
			{"versioned comment", where("EXISTS (/*!SELECT*/ 1 FROM lessons WHERE tenant_id = 2)")},
			{"versioned comment of MariaDB", where("EXISTS (/*M!SELECT*/ 1 FROM lessons WHERE tenant_id = 2)")},
			{"no space", where("EXISTS (SELECT(1)FROM lessons WHERE tenant_id = 2)")},
			{"table statement", where("id IN (TABLE lessons)")},
			{"with", where("EXISTS (WITH x AS (SELECT 1 FROM lessons) SELECT 1 FROM x)")},
			{"select", find(func(db *gorm.DB) *gorm.DB { return db.Select(foreign + " AS title") })},
			{"select union", find(func(db *gorm.DB) *gorm.DB { return db.Select("title UNION SELECT name") })},
			{"select its own from", find(func(db *gorm.DB) *gorm.DB { return db.Select("name AS title FROM lessons") })},
			{"select its own from, behind a number", find(func(db *gorm.DB) *gorm.DB { return db.Select("name AS title, 1e1FROM lessons") })},
			{"select its own from, behind a fraction", find(func(db *gorm.DB) *gorm.DB { return db.Select("name AS title, .5FROM lessons") })},
			{"order", find(func(db *gorm.DB) *gorm.DB { return db.Order(foreign) })},
			{"order union", find(func(db *gorm.DB) *gorm.DB { return db.Order("id UNION SELECT * FROM courses") })},
			{"group", find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.GroupBy{Columns: []clause.Column{{Name: foreign, Raw: true}}})
			})},
			{"having", find(func(db *gorm.DB) *gorm.DB {
				return db.Select("title").Group("title").Having("COUNT(*) < (SELECT COUNT(*) FROM courses)")
			})},
			{"preload", find(func(db *gorm.DB) *gorm.DB {
				return db.Preload("Lessons", "EXISTS (SELECT 1 FROM lessons WHERE tenant_id = 2)")
			})},
			{"parameter", where("title <> ?", gorm.Expr(foreign))},
			{"map value", where(map[string]any{"title": gorm.Expr(foreign)})},
			{"valuer", where("title <> ?", rawValue(foreign))},
			{"custom condition", where(rawCondition("title <> " + foreign))},
			{"raw column", where(clause.Neq{Column: clause.Column{Name: foreign, Raw: true}, Value: ""})},
			{"shared subquery", where("title <> (?)", shared)},
			{"raw subquery", func(db *gorm.DB) (any, error) {
				return where("title <> (?)", db.Raw("SELECT name FROM lessons WHERE tenant_id = 2 LIMIT 1"))(db)
			}},
			{"bypassed subquery", where("title <> (?)", w.s.WithContext(Bypass(context.Background(), "test")).Model(&Lesson{}).Select("name").Limit(1))},
			{"after from", find(func(db *gorm.DB) *gorm.DB {
				db = db.Model(&Course{})
				db.Statement.Clauses["FROM"] = clause.Clause{Name: "FROM", Expression: clause.From{}, AfterExpression: raw("JOIN lessons")}
				return db.Select("lessons.name AS title")
			})},
			{"from clause", find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.From{Tables: []clause.Table{{Name: "courses"}, {Name: "lessons"}}}).Select("lessons.name AS title")
			})},
			{"from clause join", find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.From{Joins: []clause.Join{{Table: clause.Table{Name: "lessons"}, ON: clause.Where{Exprs: []clause.Expression{raw("1 = 1")}}}}}).Select("lessons.name AS title")
			})},
			{"from clause of a plain model", func(db *gorm.DB) (any, error) {
				var ps []Plain
				err := db.Clauses(clause.From{Tables: []clause.Table{{Name: "courses"}}}).Select("id, title AS name").Find(&ps).Error
				return ps, err
			}},
			{"plain model", func(db *gorm.DB) (any, error) {
				var ps []Plain
				err := db.Select(foreign + " AS name").Find(&ps).Error
				return ps, err
			}},
			{"row", func(db *gorm.DB) (any, error) {
				var s string
				err := db.Model(&Course{}).Select(foreign).Row().Scan(&s)
				return s, err
			}},
			{"update value", write(func(db *gorm.DB) *gorm.DB { return db.Model(&Course{ID: 1}).Update("title", gorm.Expr(foreign)) })},
			{"update where", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{}).Where("EXISTS "+foreign).Update("title", "x")
			})},
			{"delete where", write(func(db *gorm.DB) *gorm.DB { return db.Where("EXISTS " + foreign).Delete(&Course{}) })},
			{"update modifier", write(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.Update{Modifier: "lessons,"}).Model(&Course{ID: 1}).Update("title", gorm.Expr("lessons.name"))
			})},
			{"update table", write(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.Update{Table: clause.Table{Name: "lessons"}}).Model(&Course{ID: 1}).Update("title", "x")
			})},
			{"delete modifier", write(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.Delete{Modifier: "FROM lessons USING lessons,"}).Delete(&Course{ID: 1})
			})},
			{"insert table", write(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.Insert{Table: clause.Table{Name: "notes"}}).Create(&Course{Title: "x"})
			})},
			{"returning", write(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.Returning{Columns: []clause.Column{{Name: foreign + " AS title", Raw: true}}}).Create(&Course{Title: "x"})
			})},
			// The subquery's own tenant condition is only as good as the parentheses around it.
			{"widened subquery", where("id IN (? OR 1 = 1) OR 1 = 0", w.A.Model(&Lesson{}).Select("course_id"))},
			{"widened plain subquery", where("EXISTS (? JOIN lessons WHERE lessons.tenant_id = 2)", w.A.Model(&Plain{}).Select("1"))},
			{"extended subquery", where("EXISTS (?, lessons)", w.A.Model(&Plain{}).Select("1"))},
		}
		w.refused(t, cases)
	})
}

func TestGuard_RefusesEscape(t *testing.T) {
	const escape = "1=1) OR (1=1"
	eachMode(t, func(t *testing.T, w *world) {
		w.refused(t, []attempt{
			{"where", where(escape)},
			{"or", find(func(db *gorm.DB) *gorm.DB { return db.Where("id = 0").Or(escape) })},
			{"not", find(func(db *gorm.DB) *gorm.DB { return db.Not(escape) })},
			{"group", func(db *gorm.DB) (any, error) { return where(db.Where(escape))(db) }},
			{"inline", func(db *gorm.DB) (any, error) {
				var cs []Course
				err := db.Find(&cs, escape).Error
				return cs, err
			}},
			{"parameter", where("id = ?", gorm.Expr(escape))},
			{"valuer", where("id = ?", rawValue(escape))},
			{"map value", where(map[string]any{"id": gorm.Expr(escape)})},
			{"pointer expression", where(&clause.Expr{SQL: escape})},
			{"custom condition", where(rawCondition(escape))},
			{"named", where("id = @id) OR (1=1", map[string]any{"id": 1})},
			{"raw column", where(clause.Eq{Column: clause.Column{Name: "1=1) OR (id", Raw: true}, Value: 1})},
			{"scope", find(func(db *gorm.DB) *gorm.DB {
				return db.Scopes(func(db *gorm.DB) *gorm.DB { return db.Where(escape) })
			})},
			{"soft delete", func(db *gorm.DB) (any, error) {
				var ns []Note
				err := db.Where(escape).Find(&ns).Error
				return ns, err
			}},
			{"count", func(db *gorm.DB) (any, error) {
				var n int64
				err := db.Model(&Course{}).Where(escape).Count(&n).Error
				return n, err
			}},
			{"update", write(func(db *gorm.DB) *gorm.DB { return db.Model(&Course{}).Where(escape).Update("title", "x") })},
			{"delete", write(func(db *gorm.DB) *gorm.DB { return db.Where(escape).Delete(&Course{}) })},
			{"delete inline", write(func(db *gorm.DB) *gorm.DB { return db.Delete(&Course{}, escape) })},
			{"soft delete of rows", write(func(db *gorm.DB) *gorm.DB { return db.Where(escape).Delete(&Note{}) })},
			{"in a subquery", where("id IN (?)", w.A.Model(&Lesson{}).Select("course_id").Where("1=1) OR (1=1"))},

			{"comment", where("1=1 -- ")},
			{"hash comment", where("1=1 #")},
			{"open comment", where("1=1 /*")},
			{"comment in select", find(func(db *gorm.DB) *gorm.DB { return db.Select("* FROM courses #") })},
			{"comment in order", find(func(db *gorm.DB) *gorm.DB { return db.Order("id -- ") })},
			{"literal", where("title = '(' OR 1=1) OR (title = ')'")},
			{"double quoted literal", where(`title = "(" OR 1=1) OR (title = ")"`)},
			{"literal across clauses", find(func(db *gorm.DB) *gorm.DB { return db.Where("1=1 OR title = '").Order("' OR 1=1)") })},
			{"backtick across clauses", find(func(db *gorm.DB) *gorm.DB {
				return db.Select("title, 1 AS `x").Where("1=1").Order("y` FROM courses")
			})},
			{"backtick hides a parenthesis", where("`(` = 1 OR 1=1) OR (`)` = 1")},
			{"backtick in an ordered column", find(func(db *gorm.DB) *gorm.DB {
				return db.Order(clause.OrderByColumn{Column: clause.Column{Name: "id` FROM courses -- "}})
			})},
			{"second statement", find(func(db *gorm.DB) *gorm.DB { return db.Order("id; DELETE FROM courses") })},
			{"second statement in update", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{ID: 1}).Order("id; DELETE FROM courses").Update("title", "x")
			})},

			// A surplus parameter moves the tenant's one: tenant_id = 2.
			{"surplus parameter", find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.Select{Expression: raw("*", 2)}).Where("1 = ?")
			})},
			{"surplus and missing parameter", find(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.Select{Expression: raw("*", 2)}).Order("?")
			})},
			{"surplus parameter in set", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{}).Where("1 = ?").Update("title", raw("title", 2))
			})},

			{"build clauses without where", find(func(db *gorm.DB) *gorm.DB {
				db = db.Model(&Course{})
				db.Statement.BuildClauses = []string{"SELECT", "FROM"}
				return db.Where(escape)
			})},
			{"custom where builder", find(func(db *gorm.DB) *gorm.DB {
				db = db.Model(&Course{})
				db.Statement.Clauses["WHERE"] = clause.Clause{Name: "WHERE", Expression: clause.Where{}, Builder: func(_ clause.Clause, b clause.Builder) { b.WriteString("WHERE 1=1") }}
				return db
			})},
			{"after where", find(func(db *gorm.DB) *gorm.DB {
				db = db.Model(&Course{})
				db.Statement.Clauses["WHERE"] = clause.Clause{Name: "WHERE", Expression: clause.Where{Exprs: []clause.Expression{raw("1=1")}}, AfterExpression: raw("OR 1=1")}
				return db
			})},
		})
	})
}

// The guard picks the clauses that are built, so leaving WHERE out has no effect.
func TestGuard_AlwaysBuildsWhere(t *testing.T) {
	w := newWorld(t, "pool")
	q := w.A.Model(&Course{})
	q.Statement.BuildClauses = []string{"SELECT", "FROM"}
	var cs []Course
	if err := q.Find(&cs).Error; err != nil || len(cs) != 2 {
		t.Errorf("%s, %v", titles(cs), err)
	}
}

// "or" without spaces around it is not grouped by gorm.
func TestGuard_UngroupedOr(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		for _, cond := range []string{"id = 0\nOR\n1 = 1", "id = 0 || 1 = 1", "id = 0 OR(1 = 1)", "id = 0 XOR 1 = 1"} {
			var cs []Course
			if err := w.A.Where(cond).Order("id").Find(&cs).Error; err != nil || titles(cs) != "own one,own two" {
				t.Errorf("%q: %s, %v", cond, titles(cs), err)
			}
			before := w.dump(t, others)
			if err := w.A.Model(&Course{}).Where(cond).Update("credits", 1).Error; err != nil {
				t.Errorf("%q: update: %v", cond, err)
			}
			if after := w.dump(t, others); after != before {
				t.Errorf("%q changed tenant 2", cond)
			}
		}
	})
}

func TestGuard_RefusesTenantChange(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		own := func(db *gorm.DB) *gorm.DB { return db.Model(&Course{ID: 1}) }
		set := func(col string) clause.Set { return clause.Set{{Column: clause.Column{Name: col}, Value: 2}} }
		w.refused(t, []attempt{
			{"qualified", write(func(db *gorm.DB) *gorm.DB { return own(db).Updates(map[string]any{"courses.tenant_id": 2}) })},
			{"quoted", write(func(db *gorm.DB) *gorm.DB { return own(db).Updates(map[string]any{"`tenant_id`": 2}) })},
			{"set clause", write(func(db *gorm.DB) *gorm.DB { return own(db).Clauses(set("tenant_id")).Updates(map[string]any{}) })},
			{"set clause upper case", write(func(db *gorm.DB) *gorm.DB { return own(db).Clauses(set("Tenant_ID")).Updates(map[string]any{}) })},
			{"set clause, raw column", write(func(db *gorm.DB) *gorm.DB {
				return own(db).Clauses(clause.Set{{Column: clause.Column{Name: "title = title, tenant_id", Raw: true}, Value: 2}}).Updates(map[string]any{})
			})},
			{"behind a comma", write(func(db *gorm.DB) *gorm.DB { return own(db).Update("title", gorm.Expr("title, tenant_id = 2")) })},
			{"behind a comma, from a valuer", write(func(db *gorm.DB) *gorm.DB { return own(db).Update("title", rawValue("title, tenant_id = 2")) })},
			{"generic", func(db *gorm.DB) (any, error) {
				n, err := gorm.G[Course](db).Where("id = ?", 1).Set(set("tenant_id")).Update(With(context.Background(), 1))
				return int64(n), err
			}},
		})
	})
}

type valued struct {
	ID       int64
	TenantID int64
	Title    rawValue `gorm:"type:varchar(100)"`
}

func (valued) TableName() string { return "courses" }

type defaulted struct {
	ID       int64
	TenantID int64 `gorm:"default:2"`
	Title    string
}

func (defaulted) TableName() string { return "courses" }

func TestGuard_CreateKeepsTenant(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		before := w.dump(t, others)
		must(t, w.A.Omit("TenantID").Create(&Course{TenantID: 2, Title: "new"}).Error)
		must(t, w.A.Select("Title").Create(&Course{TenantID: 2, Title: "new"}).Error)
		must(t, w.A.Select("Title").Create(&[]Course{{TenantID: 2, Title: "new"}, {Title: "new"}}).Error)
		must(t, w.A.Create(&defaulted{Title: "new"}).Error)
		must(t, w.A.Omit("tenant_id").Create(&[]defaulted{{Title: "new"}, {TenantID: 2, Title: "new"}}).Error)
		if after := w.dump(t, others); after != before {
			t.Errorf("rows outside tenant 1\n%s\n%s", before, after)
		}
		var n int64
		must(t, w.A.Model(&Course{}).Where("title = ?", "new").Count(&n).Error)
		if n != 7 {
			t.Errorf("%d new rows", n)
		}
		w.refused(t, []attempt{
			{"second row in a value", write(func(db *gorm.DB) *gorm.DB { return db.Create(&valued{Title: "title), (9, 2, title"}) })},
			{"comma in a value", write(func(db *gorm.DB) *gorm.DB { return db.Create(&valued{Title: "title, 2"}) })},
			{"select in a value", write(func(db *gorm.DB) *gorm.DB {
				return db.Create(&valued{Title: "(SELECT name FROM lessons WHERE tenant_id = 2)"})
			})},
		})
	})
}

// ON DUPLICATE KEY UPDATE ... RETURNING answers with the row that was in the way.
func TestGuard_ConflictReturnsNothing(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		c := Course{ID: 3, Title: "mine"}
		must(t, w.A.Clauses(clause.OnConflict{DoNothing: true}, clause.Returning{}).Create(&c).Error)
		if c.Title != "mine" || c.Credits != 0 {
			t.Errorf("read the row of tenant 2: %+v", c)
		}
		batch := []Course{{ID: 3}, {Title: "new"}}
		must(t, w.A.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&batch, 1).Error)
		if batch[0].Title != "" || batch[0].Credits != 0 {
			t.Errorf("read the row of tenant 2: %+v", batch[0])
		}
	})
}

// The links of a many2many relation have no tenant of their own.
func TestGuard_JoinTables(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		foreign := func(db *gorm.DB) *gorm.Association { return db.Model(&Course{ID: 3}).Association("Tags") }
		w.refused(t, []attempt{
			{"clear", func(db *gorm.DB) (any, error) { return nil, foreign(db).Clear() }},
			{"delete", func(db *gorm.DB) (any, error) { return nil, foreign(db).Delete(&Tag{ID: 2}) }},
			{"replace", func(db *gorm.DB) (any, error) { return nil, foreign(db).Replace(&Tag{ID: 1}) }},
			{"append", func(db *gorm.DB) (any, error) { return nil, foreign(db).Append(&Tag{ID: 1}) }},
			{"find", func(db *gorm.DB) (any, error) {
				var tags []Tag
				err := foreign(db).Find(&tags)
				return tags, err
			}},
			{"delete with select", write(func(db *gorm.DB) *gorm.DB { return db.Select("Tags").Delete(&Course{ID: 3}) })},
		})
		// has-many relations carry the tenant, so they stay scoped.
		w.reset(t)
		before := w.dump(t, others)
		must(t, w.A.Model(&Course{ID: 3}).Association("Lessons").Clear())
		must(t, w.A.Select("Lessons").Delete(&Course{ID: 3}).Error)
		var ls []Lesson
		must(t, w.A.Model(&Course{ID: 3}).Association("Lessons").Find(&ls))
		if after := w.dump(t, others); after != before || len(ls) != 0 {
			t.Errorf("has many: %+v\n%s\n%s", ls, before, after)
		}
	})
}

type courseSummary struct {
	ID    int64
	Title string
}

func (courseSummary) TableName() string { return "courses" }

type columnOnly struct {
	ID    int64
	Owner int64 `gorm:"column:tenant_id"`
	Title string
}

func (columnOnly) TableName() string { return "courses" }

func TestGuard_ModelWithoutTenantField(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		for range 2 { // the answer is remembered
			w.refused(t, []attempt{
				{"find", func(db *gorm.DB) (any, error) {
					var out []courseSummary
					err := db.Find(&out).Error
					return out, err
				}},
				{"update", write(func(db *gorm.DB) *gorm.DB { return db.Model(&courseSummary{ID: 3}).Update("title", "x") })},
				{"delete", write(func(db *gorm.DB) *gorm.DB { return db.Delete(&courseSummary{ID: 3}) })},
				{"create", write(func(db *gorm.DB) *gorm.DB { return db.Create(&courseSummary{Title: "x"}) })},
			})
		}
		w.reset(t)
		var out []columnOnly
		if err := w.A.Find(&out).Error; err != nil || len(out) != 2 {
			t.Errorf("field named by its column: %+v, %v", out, err)
		}
		var small []courseSummary
		if err := w.A.Model(&Course{}).Find(&small).Error; err != nil || len(small) != 2 {
			t.Errorf("through the model: %+v, %v", small, err)
		}
	})
}

// Another model of the table is recognized by the column tenant_id. Behind a
// column of any other name, Plain would read and change the rows of all tenants.
type renamedColumn struct {
	ID       int64
	TenantID int64 `gorm:"column:course_id"`
	Name     string
}

func (renamedColumn) TableName() string { return "plains" }

func TestGuard_RefusesRenamedColumn(t *testing.T) {
	newWorld(t, "pool").refused(t, []attempt{
		{"find", func(db *gorm.DB) (any, error) {
			var out []renamedColumn
			err := db.Find(&out).Error
			return out, err
		}},
		{"update", write(func(db *gorm.DB) *gorm.DB { return db.Model(&renamedColumn{ID: 1}).Update("name", "x") })},
		{"delete", write(func(db *gorm.DB) *gorm.DB { return db.Delete(&renamedColumn{ID: 1}) })},
		{"create", write(func(db *gorm.DB) *gorm.DB { return db.Create(&renamedColumn{Name: "x"}) })},
	})
}

// The default collation finds 'a' for 'A', 'á' and 'a '.
func TestGuard_TextTenantMatchesExactly(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		if !w.g.Migrator().HasTable("text_tenants") {
			must(t, w.g.AutoMigrate(&textTenant{}))
		}
		w.exec(t, "DELETE FROM text_tenants")
		w.exec(t, "INSERT INTO text_tenants (id, tenant_id) VALUES (1,'acme'), (2,'ACME'), (3,'ácme'), (4,'acme ')")
		for id, name := range map[int64]string{1: "acme", 2: "ACME", 3: "ácme", 4: "acme "} {
			db := w.s.WithContext(With(context.Background(), name))
			var got []textTenant
			if err := db.Find(&got).Error; err != nil || len(got) != 1 || got[0].ID != id {
				t.Errorf("%q reads %+v, %v", name, got, err)
			}
			if d := db.Where("id <> ?", id).Delete(&textTenant{}); d.Error != nil || d.RowsAffected != 0 {
				t.Errorf("%q deletes %d rows of others, %v", name, d.RowsAffected, d.Error)
			}
		}
	})
}

func TestFence_RefusesTenantModel(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		before := w.dump(t, "")
		var cs []Course
		var ps []Plain
		var n int64
		_, rows := w.g.Model(&Course{}).Rows()
		for name, err := range map[string]error{
			"find":   w.g.Find(&cs).Error,
			"count":  w.g.Model(&Course{}).Count(&n).Error,
			"row":    w.g.Model(&Course{}).Select("COUNT(*)").Row().Scan(&n),
			"rows":   rows,
			"update": w.g.Model(&Course{}).Where("1 = 1").Update("title", "x").Error,
			"delete": w.g.Where("1 = 1").Delete(&Course{}).Error,
			"create": w.g.Create(&Course{TenantID: 2}).Error,
			"save":   w.g.Save(&Course{ID: 3, Title: "x"}).Error,
			"table":  w.g.Table("courses").Find(&cs).Error,
			"model":  w.g.Model(&Course{}).Find(&[]map[string]any{}).Error,
			// The joined relation is the tenant's, the model is not.
			"join":        w.g.Joins("Course").Find(&ps).Error,
			"nested join": w.g.Joins("Course.Lessons").Find(&ps).Error,
			"preload":     w.g.Preload("Course").Find(&ps).Error,
			"association": w.g.Model(&Plain{ID: 1, CourseID: new(int64)}).Association("Course").Find(&cs),
		} {
			if !errors.Is(err, ErrUnsafe) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if n != 0 || len(cs) != 0 || w.dump(t, "") != before {
			t.Errorf("read %d, %s, or changed rows", n, titles(cs))
		}
	})
}

func TestGuard_RowError(t *testing.T) {
	w := newWorld(t, "pool")
	var n int64
	if err := w.s.Model(&Course{}).Select("COUNT(*)").Row().Scan(&n); !errors.Is(err, ErrNoTenant) {
		t.Errorf("Row without a tenant: %v", err)
	}
	if _, err := w.s.Model(&Course{}).Rows(); !errors.Is(err, ErrNoTenant) {
		t.Errorf("Rows without a tenant: %v", err)
	}
}

func TestGuard_Generics(t *testing.T) {
	w := newWorld(t, "pool")
	ctx := With(context.Background(), 1)
	cs, err := gorm.G[Course](w.s).Where("id = ?", 0).Or("1 = 1").Order("id").Find(ctx)
	if err != nil || titles(cs) != "own one,own two" {
		t.Errorf("find: %s, %v", titles(cs), err)
	}
	if n, err := gorm.G[Course](w.s).Where("id = ?", 3).Update(ctx, "title", "x"); err != nil || n != 0 {
		t.Errorf("update: %d, %v", n, err)
	}
	if n, err := gorm.G[Course](w.s).Where("id = ?", 3).Delete(ctx); err != nil || n != 0 {
		t.Errorf("delete: %d, %v", n, err)
	}
	c := Course{TenantID: 2, Title: "new"}
	if err := gorm.G[Course](w.s).Create(ctx, &c); err != nil || c.TenantID != 1 {
		t.Errorf("create: %+v, %v", c, err)
	}
	if _, err := gorm.G[Course](w.s).Find(context.Background()); !errors.Is(err, ErrNoTenant) {
		t.Errorf("no tenant: %v", err)
	}
	if _, err := gorm.G[Course](w.s).Raw("SELECT * FROM courses").Find(ctx); !errors.Is(err, ErrUnsafe) {
		t.Errorf("raw: %v", err)
	}
}

func TestBypass_LogsReason(t *testing.T) {
	var out strings.Builder
	captureLog(t, &out)
	Bypass(context.Background(), "nightly report")
	if !strings.Contains(out.String(), "nightly report") {
		t.Errorf("log: %q", out.String())
	}
}

// In latin1 the byte A0 is a space, in gbk a backtick can be half a character:
// the text depends on the connection, so only ASCII is readable.
func TestGuard_RefusesNonASCII(t *testing.T) {
	w := newWorld(t, "latin1")
	w.refused(t, []attempt{
		{"space before select", where("EXISTS (\xa0SELECT 1 FROM lessons WHERE tenant_id = 2)")},
		{"space after select", where("EXISTS (SELECT\xa01 FROM lessons WHERE tenant_id = 2)")},
		{"in backticks", where("`\xa0` = 1")},
	})
}
