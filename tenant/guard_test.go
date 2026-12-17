package tenant

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

// The rows of the spec's table, in order.

func TestGuard_OwnRowsOnly(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		var cs []Course
		var n int64
		check := func(name string, err error, got, want any) {
			t.Helper()
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s = %v, %v; want %v", name, got, err, want)
			}
		}
		check("list", w.A.Order("id").Find(&cs).Error, titles(cs), "own one,own two")
		check("count", w.A.Model(&Course{}).Count(&n).Error, n, int64(2))
		var names []string
		check("pluck", w.A.Model(&Course{}).Order("id").Pluck("title", &names).Error, names, []string{"own one", "own two"})
		check("or", w.A.Where("id = ?", 0).Or("1 = 1").Order("id").Find(&cs).Error, titles(cs), "own one,own two")
		check("subquery", w.A.Where("id IN (?) OR 1 = 1", w.A.Model(&Lesson{}).Select("course_id")).Order("id").Find(&cs).Error, titles(cs), "own one,own two")
		var seen []string
		err := w.A.FindInBatches(&cs, 1, func(*gorm.DB, int) error { seen = append(seen, titles(cs)); return nil }).Error
		check("batches", err, seen, []string{"own one", "own two"})
	})
}

// Entry points that share a callback with those above.
func TestGuard_OtherEntryPoints(t *testing.T) {
	w := newWorld(t, "pool")
	before := w.dump(t, others)
	var c Course
	for name, err := range map[string]error{
		"take": w.A.Take(&c, 3).Error,
		"last": w.A.Last(&c, 3).Error,
		"connection": w.A.Connection(func(tx *gorm.DB) error {
			return tx.First(&c, 3).Error
		}),
	} {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Errorf("%s: %+v, %v", name, c, err)
		}
	}
	if err := w.A.Where("id = ?", 3).FirstOrInit(&c).Error; err != nil || c.Title != "" {
		t.Errorf("first or init: %+v, %v", c, err)
	}
	d := w.A.Model(&Course{ID: 3}).UpdateColumns(map[string]any{"title": "stolen"})
	if after := w.dump(t, others); d.Error != nil || d.RowsAffected != 0 || after != before {
		t.Errorf("update columns: %d rows, %v", d.RowsAffected, d.Error)
	}
	rows, err := w.A.Model(&Course{}).Order("id").Rows()
	must(t, err)
	defer rows.Close()
	var cs []Course
	for rows.Next() {
		var c Course
		must(t, w.A.ScanRows(rows, &c))
		cs = append(cs, c)
	}
	if titles(cs) != "own one,own two" {
		t.Errorf("rows: %s", titles(cs))
	}
}

func TestGuard_ForeignID(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		before := w.dump(t, others)
		var c Course
		if err := w.A.First(&c, 3).Error; !errors.Is(err, gorm.ErrRecordNotFound) || c.Title != "" {
			t.Errorf("read: %+v, %v", c, err)
		}
		for name, d := range map[string]*gorm.DB{
			"update":       w.A.Model(&Course{ID: 3}).Update("title", "stolen"),
			"update where": w.A.Model(&Course{}).Where("id = ?", 3).Update("title", "stolen"),
			"delete":       w.A.Delete(&Course{ID: 3}),
			"delete id":    w.A.Delete(&Course{}, 3),
			"soft delete":  w.A.Delete(&Note{ID: 2}),
			"unscoped":     w.A.Unscoped().Delete(&Note{ID: 2}),
		} {
			if d.Error != nil || d.RowsAffected != 0 {
				t.Errorf("%s: %d rows, %v", name, d.RowsAffected, d.Error)
			}
		}
		if after := w.dump(t, others); after != before {
			t.Errorf("tenant 2 changed\n%s\n%s", before, after)
		}
	})
}

func TestGuard_ForgedTenant(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		before := w.dump(t, others)
		c := Course{TenantID: 2, Title: "new"}
		must(t, w.A.Create(&c).Error)
		if c.TenantID != 1 {
			t.Errorf("created for tenant %d", c.TenantID)
		}
		batch := []*Course{{TenantID: 2, Title: "new"}, {Title: "new"}}
		must(t, w.A.Create(&batch).Error)
		array := [2]Course{{TenantID: 2, Title: "new"}, {Title: "new"}}
		must(t, w.A.Create(&array).Error)
		must(t, w.A.CreateInBatches([]Course{{TenantID: 2, Title: "new"}, {Title: "new"}}, 1).Error)

		own := w.A.Model(&Course{}).Where("id = ?", 1).Session(&gorm.Session{})
		must(t, own.Update("tenant_id", 2).Error)
		must(t, own.UpdateColumn("TenantID", 2).Error)
		must(t, own.Updates(map[string]any{"tenant_id": 2, "title": "renamed"}).Error)
		must(t, own.Updates(map[string]any{"TENANT_ID": 2}).Error)
		must(t, own.Updates(Course{TenantID: 2, Credits: 11}).Error)
		must(t, own.Select("*").Omit("ID").Updates(Course{TenantID: 2, Title: "renamed", Credits: 12}).Error)
		must(t, w.A.Save(&Course{ID: 2, TenantID: 2, Title: "saved"}).Error)

		if after := w.dump(t, others); after != before {
			t.Errorf("rows outside tenant 1 changed\n%s\n%s", before, after)
		}
		var cs []Course
		must(t, w.A.Order("id").Find(&cs).Error)
		if got := titles(cs); got != "renamed,saved"+strings.Repeat(",new", 7) || cs[0].Credits != 12 {
			t.Errorf("own rows: %s, %+v", got, cs[0])
		}
	})
}

func TestGuard_SaveForeignID(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		all := clause.OnConflict{UpdateAll: true}
		w.refused(t, []attempt{
			{"save", write(func(db *gorm.DB) *gorm.DB { return db.Save(&Course{ID: 3, Title: "stolen"}) })},
			{"save slice", write(func(db *gorm.DB) *gorm.DB { return db.Save(&[]Course{{ID: 3, Title: "stolen"}}) })},
			{"update all", write(func(db *gorm.DB) *gorm.DB { return db.Clauses(all).Create(&Course{ID: 3, Title: "stolen"}) })},
			{"do updates", write(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"title"})}).Create(&Course{ID: 3, Title: "stolen"})
			})},
			// The MySQL driver ignores DoNothing when there is something to update.
			{"do nothing but update", write(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.OnConflict{DoNothing: true, DoUpdates: clause.AssignmentColumns([]string{"title"})}).Create(&Course{ID: 3, Title: "stolen"})
			})},
			{"do nothing but update all", write(func(db *gorm.DB) *gorm.DB {
				return db.Clauses(clause.OnConflict{DoNothing: true, UpdateAll: true}).Create(&Course{ID: 3, Title: "stolen"})
			})},
		})
		w.reset(t)
		before := w.dump(t, "")
		if err := w.A.Clauses(clause.OnConflict{DoNothing: true}).Create(&Course{ID: 3, Title: "stolen"}).Error; err != nil {
			t.Errorf("do nothing: %v", err)
		}
		if after := w.dump(t, ""); after != before {
			t.Errorf("do nothing changed\n%s\n%s", before, after)
		}
	})
}

type smallTenant struct {
	ID       int64
	TenantID int32
}

type pointerTenant struct {
	ID       int64
	TenantID *int64
}

type textTenant struct {
	ID       int64
	TenantID string `gorm:"size:20"`
}

func TestGuard_UnusableTenant(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		if w.g.Migrator().HasTable("small_tenants") == false {
			must(t, w.g.AutoMigrate(&smallTenant{}, &pointerTenant{}, &textTenant{}))
		}
		zero := int64(0)
		ctx := context.Background()
		for _, c := range []struct {
			name  string
			ctx   context.Context
			model any
		}{
			{"none", ctx, &Course{}},
			{"nil", With(ctx, nil), &Course{}},
			{"nil pointer", With(ctx, (*int64)(nil)), &Course{}},
			{"zero", With(ctx, 0), &Course{}},
			{"empty string", With(ctx, ""), &Course{}},
			{"empty text", With(ctx, ""), &textTenant{}},
			{"wrong type", With(ctx, "1abc"), &Course{}},
			{"struct", With(ctx, struct{}{}), &Course{}},
			{"bool", With(ctx, true), &Course{}},
			{"pointer to zero", With(ctx, &zero), &pointerTenant{}},
			{"zero into a pointer", With(ctx, int64(0)), &pointerTenant{}},
			// gorm's own conversion turned each of these into another tenant.
			{"overflow to 1", With(ctx, int64(1)<<32+1), &smallTenant{}},
			{"text overflow to 1", With(ctx, "4294967297"), &smallTenant{}},
			{"fraction to 1", With(ctx, 1.9), &Course{}},
			{"octal to 8", With(ctx, "010"), &Course{}},
			{"hex to 1", With(ctx, "0x1"), &Course{}},
		} {
			db := w.s.WithContext(c.ctx)
			before := w.dump(t, "")
			var n int64
			if err := db.Model(c.model).Count(&n).Error; !errors.Is(err, ErrNoTenant) || n != 0 {
				t.Errorf("%s: count = %d, %v", c.name, n, err)
			}
			if err := db.Create(reflect.New(reflect.TypeOf(c.model).Elem()).Interface()).Error; !errors.Is(err, ErrNoTenant) {
				t.Errorf("%s: create: %v", c.name, err)
			}
			if err := db.Model(c.model).Where("1 = 1").Update("id", 9).Error; !errors.Is(err, ErrNoTenant) {
				t.Errorf("%s: update: %v", c.name, err)
			}
			if err := db.Where("1 = 1").Delete(c.model).Error; !errors.Is(err, ErrNoTenant) {
				t.Errorf("%s: delete: %v", c.name, err)
			}
			if after := w.dump(t, ""); after != before {
				t.Errorf("%s: rows changed", c.name)
			}
		}
		one := int64(1)
		for _, id := range []any{1, uint8(1), "1", 1.0, &one, []byte("1")} {
			var n int64
			if err := w.s.WithContext(With(ctx, id)).Model(&Course{}).Count(&n).Error; err != nil || n != 2 {
				t.Errorf("tenant %T(%v): count = %d, %v", id, id, n, err)
			}
		}
		// A number against a text column would match every text that does not start with a digit.
		w.exec(t, "DELETE FROM text_tenants")
		w.exec(t, "INSERT INTO text_tenants (tenant_id) VALUES ('1'), ('1x')")
		var n int64
		if err := w.A.Model(&textTenant{}).Count(&n).Error; err != nil || n != 1 {
			t.Errorf("number against a text column: %d, %v", n, err)
		}
	})
}

func TestGuard_RefusesUnscopable(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		var n int64
		w.refused(t, []attempt{
			{"raw", find(func(db *gorm.DB) *gorm.DB { return db.Raw("SELECT * FROM courses") })},
			{"raw scan", func(db *gorm.DB) (any, error) {
				var cs []Course
				err := db.Raw("SELECT * FROM courses").Scan(&cs).Error
				return cs, err
			}},
			{"raw row", func(db *gorm.DB) (any, error) {
				err := db.Raw("SELECT COUNT(*) FROM courses").Row().Scan(&n)
				return n, err
			}},
			{"raw before create", write(func(db *gorm.DB) *gorm.DB { return db.Raw("DELETE FROM courses").Create(&Course{Title: "x"}) })},
			{"raw before update", write(func(db *gorm.DB) *gorm.DB {
				return db.Raw("DELETE FROM courses").Model(&Course{ID: 1}).Update("title", "x")
			})},
			{"raw before delete", write(func(db *gorm.DB) *gorm.DB { return db.Raw("DELETE FROM courses").Delete(&Course{ID: 1}) })},
			{"exec", write(func(db *gorm.DB) *gorm.DB { return db.Exec("DELETE FROM courses") })},
			{"exec on a table without a tenant", write(func(db *gorm.DB) *gorm.DB { return db.Exec("DELETE FROM plains") })},
			{"table", func(db *gorm.DB) (any, error) {
				rows := []map[string]any{}
				err := db.Table("courses").Find(&rows).Error
				return rows, err
			}},
			{"table count", func(db *gorm.DB) (any, error) {
				var n int64
				err := db.Table("courses").Count(&n).Error
				return n, err
			}},
			{"table of another model", func(db *gorm.DB) (any, error) {
				var ps []Plain
				err := db.Table("courses").Select("id, title AS name").Find(&ps).Error
				return ps, err
			}},
			{"table alias", find(func(db *gorm.DB) *gorm.DB { return db.Table("courses AS c") })},
			{"table list", find(func(db *gorm.DB) *gorm.DB { return db.Table("lessons, courses") })},
			{"string join", find(func(db *gorm.DB) *gorm.DB { return db.Joins("JOIN lessons ON 1 = 1").Select("lessons.name AS title") })},
			{"string join from a plain model", func(db *gorm.DB) (any, error) {
				var ps []Plain
				err := db.Joins("JOIN courses ON 1 = 1").Select("courses.title AS name").Find(&ps).Error
				return ps, err
			}},
			{"relation join", func(db *gorm.DB) (any, error) {
				var ls []Lesson
				err := db.Joins("Course").Find(&ls).Error
				return ls, err
			}},
			{"generic join", func(db *gorm.DB) (any, error) {
				return gorm.G[Lesson](db).Joins(clause.InnerJoin.Association("Course"), nil).Find(With(context.Background(), 1))
			}},
			{"create from a map", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{}).Create(map[string]any{"title": "x", "tenant_id": 2})
			})},
			{"create from maps", write(func(db *gorm.DB) *gorm.DB {
				return db.Model(&Course{}).Create(&[]map[string]any{{"title": "x", "tenant_id": 2}})
			})},
			{"create from another struct", write(func(db *gorm.DB) *gorm.DB { return db.Model(&Course{}).Create(&Plain{ID: 9, Name: "x"}) })},
			{"migrator", func(db *gorm.DB) (any, error) { return nil, db.Migrator().DropTable(&Course{}) }},
		})
	})
}

func TestBypass(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		all := w.s.WithContext(Bypass(context.Background(), "nightly report"))
		var cs []Course
		if err := all.Raw("SELECT * FROM courses ORDER BY id").Scan(&cs).Error; err != nil || len(cs) != 4 {
			t.Errorf("raw: %s, %v", titles(cs), err)
		}
		if err := all.Order("id").Find(&cs).Error; err != nil || len(cs) != 4 {
			t.Errorf("find: %s, %v", titles(cs), err)
		}
		if err := all.Joins("JOIN lessons ON lessons.course_id = courses.id AND lessons.name <> ''").Find(&cs).Error; err != nil || len(cs) != 2 {
			t.Errorf("join: %s, %v", titles(cs), err)
		}
		must(t, all.Exec("UPDATE courses SET title = 'x' WHERE id = 3").Error)
		must(t, all.Create(&Course{TenantID: 2, Title: "for tenant 2"}).Error)
		must(t, all.Model(&Course{ID: 1}).Update("tenant_id", 2).Error)
		if err := w.g.WithContext(Bypass(context.Background(), "report")).Where("tenant_id = 2").Find(&cs).Error; err != nil || len(cs) != 4 {
			t.Errorf("shared handle: %s, %v", titles(cs), err)
		}
		// Binding a tenant ends the bypass.
		one := w.s.WithContext(With(Bypass(context.Background(), "loop"), int64(1)))
		if err := one.Find(&cs).Error; err != nil || titles(cs) != "own two" {
			t.Errorf("With after Bypass: %s, %v", titles(cs), err)
		}
	})
}

func TestGuard_NestedTransaction(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		var c Course
		must(t, w.A.Transaction(func(tx *gorm.DB) error {
			must(t, tx.Model(&Course{ID: 1}).Update("title", "outer").Error)
			err := tx.Transaction(func(tx *gorm.DB) error {
				must(t, tx.Model(&Course{ID: 1}).Update("title", "inner").Error)
				if err := tx.First(&c, 3).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
					t.Errorf("foreign row in a nested transaction: %v", err)
				}
				return errors.New("roll back")
			})
			if err == nil || err.Error() != "roll back" {
				t.Errorf("inner: %v", err)
			}
			return nil
		}))
		must(t, w.A.First(&c, 1).Error)
		if c.Title != "outer" {
			t.Errorf("title = %q", c.Title)
		}
		w.refused(t, []attempt{
			{"smuggled", write(func(db *gorm.DB) *gorm.DB { return db.Exec("SAVEPOINT a; DELETE FROM courses") })},
			{"newline", write(func(db *gorm.DB) *gorm.DB { return db.Exec("SAVEPOINT a\n; DELETE FROM courses") })},
			{"savepoint name", write(func(db *gorm.DB) *gorm.DB { return db.SavePoint("a; DELETE FROM courses") })},
		})
	})
}

func TestGuard_CtxlessSubquery(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		for name, sub := range map[string]*gorm.DB{"guarded": w.s, "shared": w.g} {
			var cs []Course
			if err := w.A.Where("id IN (?) OR 1 = 1", sub.Model(&Lesson{}).Select("course_id")).Find(&cs).Error; !errors.Is(err, ErrUnsafe) || len(cs) != 0 {
				t.Errorf("%s: %s, %v", name, titles(cs), err)
			}
			var ps []Plain
			if err := w.s.Where("1 = 1 OR id IN (?)", sub.Model(&Lesson{}).Select("course_id")).Find(&ps).Error; !errors.Is(err, ErrUnsafe) || len(ps) != 0 {
				t.Errorf("%s in a plain query: %v, %v", name, ps, err)
			}
		}
	})
}

func TestGuard_SharedHandleUntouched(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		must(t, w.g.AutoMigrate(models...))
		must(t, w.g.Exec("UPDATE courses SET title = title").Error)
		for _, db := range []*gorm.DB{w.g, w.s} {
			p := Plain{Name: "p"}
			must(t, db.Create(&p).Error)
			must(t, db.Model(&p).Update("name", "q").Error)
			var ps []Plain
			if err := db.Where("name = 'q'").Find(&ps).Error; db == w.g && (err != nil || len(ps) != 1) {
				t.Errorf("find: %v, %v", ps, err)
			}
			if err := db.Where("name = ?", "q").Find(&ps).Error; err != nil || len(ps) != 1 {
				t.Errorf("find: %v, %v", ps, err)
			}
			must(t, db.Delete(&p).Error)
		}
	})
}

func TestGuard_KeepsConfig(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	cfg := &gorm.Config{
		SkipDefaultTransaction: true, DefaultTransactionTimeout: time.Minute, DefaultContextTimeout: time.Minute,
		NamingStrategy: schema.NamingStrategy{TablePrefix: "kept_"}, FullSaveAssociations: true, Logger: logger.Discard.LogMode(logger.Info),
		NowFunc: now, PrepareStmt: true, PrepareStmtMaxSize: 7, PrepareStmtTTL: time.Minute, IgnoreRelationshipsWhenMigrating: true,
		DisableNestedTransaction: true, AllowGlobalUpdate: true, QueryFields: true, CreateBatchSize: 50, TranslateError: true, PropagateUnscoped: true,
	}
	g := open(t, nil, cfg)
	s, err := Guard(g)
	must(t, err)
	want, got := reflect.ValueOf(*g.Config), reflect.ValueOf(*s.Config)
	for i := range want.NumField() {
		f := want.Type().Field(i)
		switch f.Name {
		case "ClauseBuilders", "ConnPool", "Dialector", "Plugins", "callbacks", "cacheStore":
			continue // the handle's own
		case "NowFunc":
			if want.Field(i).Pointer() != got.Field(i).Pointer() {
				t.Error("NowFunc differs")
			}
			continue
		}
		if !reflect.DeepEqual(want.Field(i).Interface(), got.Field(i).Interface()) {
			t.Errorf("%s = %v, want %v", f.Name, got.Field(i), want.Field(i))
		}
	}
	// gorm.io/datatypes picks its SQL by this.
	if w, g := g.Dialector.(*mysql.Dialector).ServerVersion, s.Dialector.(*mysql.Dialector).ServerVersion; w == "" || w != g {
		t.Errorf("ServerVersion = %q, want %q", g, w)
	}

	must(t, g.AutoMigrate(&Course{}))
	must(t, g.Exec("DELETE FROM kept_courses").Error)
	A := s.WithContext(With(context.Background(), int64(1)))
	must(t, A.Create(&Course{ID: 1, Title: "own"}).Error)
	if err := A.Create(&Course{ID: 1, Title: "own"}).Error; !errors.Is(err, gorm.ErrDuplicatedKey) {
		t.Errorf("TranslateError: %v", err)
	}
	if err := A.Where("EXISTS (SELECT 1 FROM kept_courses)").Find(&[]Course{}).Error; !errors.Is(err, ErrUnsafe) {
		t.Errorf("foreign select: %v", err)
	}
	// AllowGlobalUpdate allows every row of the tenant, not of the table.
	must(t, g.Exec("INSERT INTO kept_courses (id, tenant_id, title) VALUES (2, 2, 'secret')").Error)
	must(t, A.Model(&Course{}).Update("title", "renamed").Error)
	must(t, A.Delete(&Course{}).Error)
	var left []string
	must(t, g.Raw("SELECT title FROM kept_courses").Scan(&left).Error)
	if !reflect.DeepEqual(left, []string{"secret"}) {
		t.Errorf("after a global update and delete: %v", left)
	}

	if _, err := Guard(g.Session(&gorm.Session{DryRun: true})); err != nil {
		t.Errorf("a session: %v", err)
	}
}

func TestGuard_CalledTwice(t *testing.T) {
	w := newWorld(t, "pool")
	again, err := Guard(w.g)
	must(t, err)
	tx := w.g.Begin()
	defer tx.Rollback()
	inTx, err := Guard(tx)
	must(t, err)
	if n := len(w.g.Plugins); n != 1 {
		t.Errorf("%d plugins on the shared handle, want the one fence", n)
	}
	for name, s := range map[string]*gorm.DB{"first": w.s, "second": again, "in a transaction": inTx} {
		var cs []Course
		if err := s.WithContext(With(context.Background(), int64(1))).Find(&cs).Error; err != nil || len(cs) != 2 {
			t.Errorf("%s: %s, %v", name, titles(cs), err)
		}
	}
	if err := w.g.Find(&[]Course{}).Error; !errors.Is(err, ErrUnsafe) {
		t.Errorf("shared handle: %v", err)
	}
	if _, err := Guard(&gorm.DB{Config: &gorm.Config{Dialector: notMySQL{w.g.Dialector}}}); err == nil {
		t.Error("another database is accepted")
	}
}

type notMySQL struct{ gorm.Dialector }

func (notMySQL) Name() string { return "postgres" }

func TestGuard_AllowsOwnStatements(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		list := func(name, want string, q *gorm.DB) {
			t.Helper()
			var cs []Course
			if err := q.Order("courses.id").Find(&cs).Error; err != nil || titles(cs) != want {
				t.Errorf("%s: %q, %v; want %q", name, titles(cs), err, want)
			}
		}
		A := w.A
		list("balanced", "own one,own two", A.Where("(id > 0 AND (title <> ?))", ""))
		list("own subquery", "own one", A.Where("id IN (?)", A.Model(&Lesson{}).Select("course_id").Where("name <> ?", "")))
		list("plain subquery", "own one", A.Where("id IN (?)", A.Model(&Plain{}).Select("course_id")))
		list("nested subquery", "own one", A.Where("id IN (?)", A.Model(&Lesson{}).Select("course_id").Where("course_id IN (?)", A.Model(&Course{}).Select("id"))))
		list("value with sql", "own one,own two", A.Where("title <> ?", "select 1 from x -- ' ("))
		list("slices", "own one", A.Where("id IN ?", []int{1, 3}).Where("id IN (?)", []int{1, 3}).Where("title NOT IN ?", []string{"x", "y"}))
		list("empty slice", "", A.Where("id IN ?", []int{}))
		list("pairs", "own one", A.Where("(id, credits) IN ?", [][]any{{1, 10}, {3, 30}}))
		list("named", "own one", A.Where("id = @id OR title = @title", map[string]any{"id": 1, "title": "secret one"}))
		list("struct and map", "own one", A.Where(&Course{Credits: 10}).Where(map[string]any{"id": []int{1, 2}}))
		list("not", "own two", A.Not("id = ?", 1))
		list("group", "own one", A.Where(A.Where("id = ?", 1).Or("id = ?", 3)))
		list("group on the shared handle", "own one", A.Where(w.g.Where("id = ?", 1).Or("id = ?", 3)))
		list("like", "own one", A.Where("title LIKE ? ESCAPE ?", "%one%", "!"))
		list("backticks", "own one", A.Where("`courses`.`id` = ?", 1))
		list("selected words", "own one,own two", A.Select("id, title, credits AS selected_tables"))
		list("limit", "own two", A.Limit(1).Offset(1))
		list("for update", "own one,own two", A.Clauses(clause.Locking{Strength: "UPDATE"}))
		list("for share", "own one,own two", A.Clauses(clause.Locking{Strength: "SHARE"}))
		list("gorm expression", "own one", A.Where("id = ?", gorm.Expr("? + ?", 1, 0)))
		list("own table named", "own one,own two", A.Table("courses"))
		list("scope", "own one", A.Scopes(func(db *gorm.DB) *gorm.DB { return db.Where("id = ?", 1) }))
		list("star", "own one,own two", A.Select("*"))

		var cs []Course
		byList := clause.OrderBy{Expression: clause.Expr{SQL: "FIELD(id, ?)", Vars: []any{[]int{2, 1}}, WithoutParentheses: true}}
		if err := A.Clauses(byList).Find(&cs).Error; err != nil || titles(cs) != "own two,own one" {
			t.Errorf("order by expression: %s, %v", titles(cs), err)
		}
		must(t, A.Preload("Lessons").Preload("Tags").Order("id").Find(&cs).Error)
		if len(cs) != 2 || len(cs[0].Lessons) != 1 || len(cs[0].Tags) != 1 || len(cs[1].Lessons) != 0 {
			t.Errorf("preload: %+v", cs)
		}
		must(t, A.Preload("Lessons", "name <> ?", "").Preload("Tags", func(db *gorm.DB) *gorm.DB { return db.Order("name") }).Find(&cs).Error)

		var n int64
		for name, q := range map[string]*gorm.DB{
			"count": A.Model(&Course{}), "count distinct": A.Model(&Course{}).Distinct("title"), "count column": A.Model(&Course{}).Select("title"),
			"count group": A.Model(&Course{}).Group("title"), "count having": A.Model(&Course{}).Select("title").Group("title").Having("COUNT(*) > ?", 0),
		} {
			if err := q.Count(&n).Error; err != nil || n != 2 {
				t.Errorf("%s: %d, %v", name, n, err)
			}
		}
		if err := A.Model(&Course{}).Select("COUNT(*)").Row().Scan(&n); err != nil || n != 2 {
			t.Errorf("row: %d, %v", n, err)
		}
		var sum struct{ Total int64 }
		if err := A.Model(&Course{}).Select("SUM(credits) AS total").Scan(&sum).Error; err != nil || sum.Total != 30 {
			t.Errorf("scan into a struct: %+v, %v", sum, err)
		}
		var small []struct{ Title string }
		if err := A.Model(&Course{}).Select("title").Distinct().Find(&small).Error; err != nil || len(small) != 2 {
			t.Errorf("smaller struct: %+v, %v", small, err)
		}
		if err := A.Model(&Course{}).Select("(?) AS total", A.Model(&Lesson{}).Select("COUNT(*)")).Limit(1).Scan(&sum).Error; err != nil || sum.Total != 1 {
			t.Errorf("subquery as a column: %+v, %v", sum, err)
		}

		// The same statement used twice, and the first one left as it was.
		q := A.Model(&Course{}).Where("id = ?", 1).Or("id = ?", 3)
		must(t, q.Count(&n).Error)
		must(t, q.Find(&cs).Error)
		if n != 1 || titles(cs) != "own one" {
			t.Errorf("reuse: %d, %s", n, titles(cs))
		}

		var notes []Note
		if err := A.Where("id = ?", 1).Or("1 = 1").Find(&notes).Error; err != nil || len(notes) != 1 {
			t.Errorf("soft delete: %+v, %v", notes, err)
		}
		if err := A.Unscoped().Find(&notes).Error; err != nil || len(notes) != 2 {
			t.Errorf("unscoped: %+v, %v", notes, err)
		}
		if d := A.Delete(&Note{ID: 1}); d.Error != nil || d.RowsAffected != 1 {
			t.Errorf("soft delete: %d, %v", d.RowsAffected, d.Error)
		}

		must(t, A.Model(&Course{ID: 1}).Updates(map[string]any{"credits": gorm.Expr("credits + ?", 1), "title": gorm.Expr("CONCAT(title, ?)", "!")}).Error)
		must(t, A.Model(&Course{ID: 2}).Update("title", A.Model(&Lesson{}).Select("name").Limit(1)).Error)
		must(t, A.Where("id > ?", 0).Order("id").Limit(1).Delete(&Lesson{}).Error)
		list("after updates", "own one!,own lesson", A)
		one := Course{}
		must(t, A.Where(Course{Title: "fresh"}).Attrs(Course{Credits: 5}).FirstOrCreate(&one).Error)
		if one.ID == 0 || one.TenantID != 1 || one.Title != "fresh" || one.Credits != 5 {
			t.Errorf("first or create: %+v", one)
		}
		two := Course{}
		must(t, A.Where(Course{Title: "fresh"}).Where("credits = ?", 5).Assign(Course{Credits: 6}).FirstOrCreate(&two).Error)
		if two.ID != one.ID || two.Credits != 6 {
			t.Errorf("first or create, second time: %+v", two)
		}
		must(t, A.Select("Title").Create(&Course{Title: "only title", Credits: 9}).Error)
		list("create with Select", "only title", A.Where("title = ? AND credits IS NULL", "only title"))

		if sql := A.ToSQL(func(tx *gorm.DB) *gorm.DB { return tx.Find(&cs) }); !strings.Contains(sql, "`tenant_id` = 1") {
			t.Errorf("ToSQL: %s", sql)
		}
	})
}

// The guard's own condition must not count as the caller's: deleting without a
// condition stays an error instead of emptying the tenant.
func TestGuard_MissingWhere(t *testing.T) {
	eachMode(t, func(t *testing.T, w *world) {
		before := w.dump(t, "")
		again := w.A.Model(&Course{})
		var n int64
		must(t, again.Count(&n).Error)
		for name, d := range map[string]*gorm.DB{
			"delete":             w.A.Delete(&Course{}),
			"update":             w.A.Model(&Course{}).Update("title", "x"),
			"soft delete":        w.A.Delete(&Note{}),
			"soft delete update": w.A.Model(&Note{}).Update("body", "x"),
			"after a count":      again.Delete(&Course{}),
		} {
			if !errors.Is(d.Error, gorm.ErrMissingWhereClause) {
				t.Errorf("%s: %v", name, d.Error)
			}
		}
		if after := w.dump(t, ""); after != before {
			t.Errorf("changed\n%s\n%s", before, after)
		}
	})
}

func TestGuard_ConcurrentTenants(t *testing.T) {
	w := newWorld(t, "pool")
	omit := w.s.Omit("Credits", "Lessons", "Tags").Session(&gorm.Session{}) // shared by all goroutines
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			id := int64(i%2 + 1)
			db := omit.WithContext(With(context.Background(), id))
			for j := range 20 {
				c := Course{Title: fmt.Sprint("t", id)}
				if err := db.Create(&c).Error; err != nil {
					t.Error(err)
				}
				if err := db.Model(&c).Update("title", fmt.Sprint("t", id, "-", j)).Error; err != nil {
					t.Error(err)
				}
				var cs []Course
				if err := db.Where("id = ?", c.ID).Or("title LIKE ?", "t%").Find(&cs).Error; err != nil {
					t.Error(err)
				}
				for _, c := range cs {
					if c.TenantID != id {
						t.Errorf("tenant %d read a row of %d", id, c.TenantID)
					}
				}
			}
		})
	}
	wg.Wait()
	var wrong int64
	must(t, w.g.Raw("SELECT COUNT(*) FROM courses WHERE title LIKE 't%' AND title NOT LIKE CONCAT('t', tenant_id, '%')").Scan(&wrong).Error)
	if wrong != 0 {
		t.Errorf("%d rows stored for the wrong tenant", wrong)
	}
}

func TestGuard_InvalidDest(t *testing.T) {
	w := newWorld(t, "pool")
	for name, dest := range map[string]any{"nil element": &[]*Course{{Title: "x"}, nil}, "empty": &[]Course{}, "nil": nil, "nil pointer": (*Course)(nil)} {
		if err := w.A.Create(dest).Error; err == nil {
			t.Errorf("%s: no error", name)
		}
		if err := w.A.Model(&Course{}).Create(dest).Error; err == nil && dest != nil {
			t.Errorf("%s with a model: no error", name)
		}
	}
}

// What the guard does not stop. If one of these starts to fail, update the README.
func TestGuard_KnownLimit_RawOnShared(t *testing.T) {
	w := newWorld(t, "pool")
	var cs []Course
	if err := w.g.Raw("SELECT * FROM courses").Scan(&cs).Error; err != nil || len(cs) != 4 {
		t.Errorf("Raw: %s, %v", titles(cs), err)
	}
	var rows []map[string]any
	if err := w.g.Table("courses").Find(&rows).Error; err != nil || len(rows) != 4 {
		t.Errorf("Table into maps: %d, %v", len(rows), err)
	}
	var ps []Plain
	if err := w.g.Where("id IN (SELECT id FROM courses WHERE tenant_id = 1)").Find(&ps).Error; err != nil || len(ps) != 1 {
		t.Errorf("fragment: %v, %v", ps, err)
	}
}
