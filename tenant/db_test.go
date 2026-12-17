package tenant

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Course struct {
	ID       int64
	TenantID int64  `gorm:"index"`
	Title    string `gorm:"size:100"`
	Credits  int
	Lessons  []Lesson
	Tags     []Tag `gorm:"many2many:course_tags"`
}

type Lesson struct {
	ID       int64
	TenantID int64
	CourseID int64
	Name     string `gorm:"size:100"`
	Course   *Course
}

type Tag struct {
	ID       int64
	TenantID int64
	Name     string `gorm:"size:100"`
}

type Note struct {
	ID        int64
	TenantID  int64
	Body      string `gorm:"size:100"`
	DeletedAt gorm.DeletedAt
}

// Plain has no tenant.
type Plain struct {
	ID       int64
	Name     string `gorm:"size:100"`
	CourseID *int64
	Course   *Course
}

var models = []any{&Course{}, &Lesson{}, &Tag{}, &Note{}, &Plain{}}
var tables = []string{"courses", "lessons", "tags", "course_tags", "notes", "plains"}

// Rows of tenant 1 are called "own ...", rows of tenant 2 "secret ...".
var seed = []string{
	`INSERT INTO courses (id, tenant_id, title, credits) VALUES (1,1,'own one',10),(2,1,'own two',20),(3,2,'secret one',30),(4,2,'secret two',40)`,
	`INSERT INTO lessons (id, tenant_id, course_id, name) VALUES (1,1,1,'own lesson'),(2,2,3,'secret lesson')`,
	`INSERT INTO tags (id, tenant_id, name) VALUES (1,1,'own tag'),(2,2,'secret tag')`,
	`INSERT INTO course_tags (course_id, tag_id) VALUES (1,1),(3,2)`,
	`INSERT INTO notes (id, tenant_id, body, deleted_at) VALUES (1,1,'own note',NULL),(2,2,'secret note',NULL),(3,1,'own deleted','2026-01-01')`,
	`INSERT INTO plains (id, name, course_id) VALUES (1,'plain',1)`,
}

// createDB makes a fresh database next to the one in the DSN, once per test binary.
var createDB = sync.OnceValues(func() (*driver.Config, error) {
	cfg, err := driver.ParseDSN(os.Getenv("QTOOLKIT_TEST_DSN"))
	if err != nil {
		return nil, err
	}
	admin, err := gorm.Open(mysql.Open(cfg.FormatDSN()), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return nil, err
	}
	cfg.DBName += "_tenant"
	// A lock that is never released fails the test instead of hanging it.
	cfg.Params = map[string]string{"lock_wait_timeout": "10", "innodb_lock_wait_timeout": "10"}
	for _, q := range []string{"DROP DATABASE IF EXISTS `" + cfg.DBName + "`", "CREATE DATABASE `" + cfg.DBName + "` CHARACTER SET utf8mb4"} {
		if err := admin.Exec(q).Error; err != nil {
			return nil, err
		}
	}
	pool, err := admin.DB()
	if err != nil {
		return nil, err
	}
	return cfg, pool.Close()
})

func open(t testing.TB, set func(*driver.Config), cfg *gorm.Config) *gorm.DB {
	t.Helper()
	if os.Getenv("QTOOLKIT_TEST_DSN") == "" {
		if os.Getenv("CI") == "true" {
			t.Fatal("QTOOLKIT_TEST_DSN is not set")
		}
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	base, err := createDB()
	if err != nil {
		t.Fatal(err)
	}
	c := base.Clone()
	if set != nil {
		set(c)
	}
	cfg.Logger = cmp.Or(cfg.Logger, logger.Discard)
	cfg.DisableForeignKeyConstraintWhenMigrating = true
	g, err := gorm.Open(mysql.Open(c.FormatDSN()), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := g.DB(); err == nil {
			pool.Close()
		}
	})
	return g
}

// world is one way to open the handles, with the seed rows of two tenants.
type world struct {
	g, s *gorm.DB // shared and guarded handle
	A, B *gorm.DB // guarded, bound to tenant 1 and 2
}

func newWorld(t testing.TB, mode string) *world {
	t.Helper()
	cfg, set := &gorm.Config{}, func(*driver.Config) {}
	switch mode {
	case "prepared":
		cfg.PrepareStmt = true
	case "latin1":
		set = func(c *driver.Config) { c.Params["charset"] = "latin1" }
	case "interpolate": // the DSN that forgives the most
		set = func(c *driver.Config) { c.InterpolateParams, c.MultiStatements = true, true }
	}
	g := open(t, set, cfg)
	if err := g.AutoMigrate(models...); err != nil {
		t.Fatal(err)
	}
	if mode == "tx" {
		g = g.Begin()
		t.Cleanup(func() { g.Rollback() })
	}
	s, err := Guard(g)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{g: g, s: s, A: s.WithContext(With(context.Background(), int64(1))), B: s.WithContext(With(context.Background(), int64(2)))}
	w.reset(t)
	return w
}

func eachMode(t *testing.T, f func(t *testing.T, w *world)) {
	for _, mode := range []string{"pool", "tx", "prepared", "interpolate"} {
		t.Run(mode, func(t *testing.T) { f(t, newWorld(t, mode)) })
	}
}

func (w *world) reset(t testing.TB) {
	t.Helper()
	for _, name := range tables {
		w.exec(t, "DELETE FROM "+name)
	}
	for _, q := range seed {
		w.exec(t, q)
	}
}

// exec and dump use raw SQL on the shared handle, which the guard does not touch.
func (w *world) exec(t testing.TB, q string) {
	t.Helper()
	if err := w.g.Exec(q).Error; err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (w *world) dump(t testing.TB, where string) string {
	t.Helper()
	var b strings.Builder
	for _, name := range tables {
		cond := where
		switch {
		case name == "course_tags" && where != "":
			cond = "WHERE course_id > 2"
		case name == "plains":
			cond = ""
		}
		rows := []map[string]any{}
		if err := w.g.Raw("SELECT * FROM " + name + " " + cond + " ORDER BY 1, 2").Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&b, name, rows)
	}
	return b.String()
}

const others = "WHERE tenant_id <> 1" // rows tenant 1 must never change or create

type attempt struct {
	name string
	run  func(db *gorm.DB) (any, error)
}

// refused runs every attempt as tenant 1: ErrUnsafe, nothing read, nothing changed.
func (w *world) refused(t *testing.T, cases []attempt) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w.reset(t)
			before := w.dump(t, "")
			got, err := c.run(w.A)
			if !errors.Is(err, ErrUnsafe) {
				t.Errorf("err = %v, want ErrUnsafe", err)
			}
			if leaks(got) {
				t.Errorf("read tenant 2: %v", got)
			}
			if after := w.dump(t, ""); after != before {
				t.Errorf("changed rows\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// leaks reports rows of tenant 2; for a number, any value but 0.
func leaks(got any) bool {
	if n, ok := got.(int64); ok {
		return n != 0
	}
	return strings.Contains(fmt.Sprintf("%q", got), "secret")
}

func find(q func(db *gorm.DB) *gorm.DB) func(db *gorm.DB) (any, error) {
	return func(db *gorm.DB) (any, error) {
		var out []Course
		err := q(db).Find(&out).Error
		return out, err
	}
}

func where(query any, args ...any) func(db *gorm.DB) (any, error) {
	return find(func(db *gorm.DB) *gorm.DB { return db.Where(query, args...) })
}

func write(q func(db *gorm.DB) *gorm.DB) func(db *gorm.DB) (any, error) {
	return func(db *gorm.DB) (any, error) { return nil, q(db).Error }
}

func titles(cs []Course) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Title)
	}
	return strings.Join(out, ",")
}

func captureLog(t testing.TB, w io.Writer) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(w, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
