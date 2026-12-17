package gen

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mountTest = `package course

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/crud/crudtest"
)

func TestMountAndList(t *testing.T) {
	db := crudtest.DB(t, &Course{})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Resource.Mount(r, "/courses", db)

	row := valid()
	require.NoError(t, db.Create(&row).Error)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/courses", nil))
	assert.Equal(t, 200, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "\"total\":1")
}
`

// The generated action tests are placeholders that skip; anything else skipping
// means the database was missing.
var skipped = regexp.MustCompile(`--- SKIP: (TestResource|TestMountAndList)`)

// wide has one field of every type and rule that changes the generated code,
// including a MySQL reserved word as a column name.
var wide = Options{
	Name: "Course",
	Fields: []string{
		"title:string:required,max=200,unique",
		"code:string:index",
		"summary:text",
		"credits:int:min=0,filter",
		"price:int64:min=0",
		"level:string:oneof=a|b,default=a,filter",
		"limit:int:default=5",
		"featured:bool:default=true,filter",
		"startsAt:time:required",
		"endsAt:time",
		"extra:json",
		"owner:string:create,max=20",
		"note:string:readonly",
	},
	Actions: []string{"publish"},
}

// TestMake_GeneratedPackageBuildsAndPasses generates into a module of its own,
// which sees the repository's api and crud through a go.work, then vets and
// tests it against the real database.
func TestMake_GeneratedPackageBuildsAndPasses(t *testing.T) {
	generateAndTest(t, wide, "course", "Course", nil)
}

// A tenant resource: the contract runs on a guarded handle with two tenants.
func TestMake_TenantPackageBuildsAndPasses(t *testing.T) {
	o := wide
	o.Tenant = true
	generateAndTest(t, o, "course", "Course", nil)
}

// generateAndTest runs Make for o in a fresh module, then vets and tests the
// package pkg, whose model type is typ.
func generateAndTest(t *testing.T, o Options, pkg, typ string, extra map[string]string) string {
	t.Helper()
	repo, err := filepath.Abs("../..")
	require.NoError(t, err)
	tmp := t.TempDir()
	app := filepath.Join(tmp, "app")
	require.NoError(t, os.MkdirAll(app, 0o755))
	write := func(p, s string) { require.NoError(t, os.WriteFile(p, []byte(s), 0o644)) }

	work := "go 1.26.0\n\nuse ./app\n"
	for _, m := range []string{"api", "crud", "tenant"} {
		work += fmt.Sprintf("use %s\nreplace github.com/wordgate/qtoolkit/%s v0.0.0-00010101000000-000000000000 => %[1]s\n", filepath.Join(repo, m), m)
	}
	write(filepath.Join(tmp, "go.work"), work)
	write(filepath.Join(app, "go.mod"), "module example.com/app\n\ngo 1.26.0\n")

	_, err = Make(app, o)
	require.NoError(t, err)
	dir := filepath.Join(app, "internal", pkg)
	test := strings.NewReplacer("package course", "package "+pkg, "Course", typ).Replace(mountTest)
	write(filepath.Join(dir, "mount_test.go"), test)
	for name, src := range extra {
		write(filepath.Join(dir, name), src)
	}

	run := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = app
		cmd.Env = append(os.Environ(), "GOWORK="+filepath.Join(tmp, "go.work"), "GOFLAGS=", "GIN_MODE=release")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "go %s:\n%s", strings.Join(args, " "), out)
		return string(out)
	}
	run("vet", "./...")
	out := run("test", "-count=1", "-v", "./...")
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "--- PASS") { // not SKIP lines: the suite fails on those
			t.Log(strings.TrimSpace(line))
		}
	}
	if skipped.MatchString(out) {
		t.Skip("generated tests were skipped (QTOOLKIT_TEST_DSN not set)")
	}
	model, err := os.ReadFile(filepath.Join(dir, "model.go"))
	require.NoError(t, err)
	if strings.Contains(string(model), "TenantID") {
		assert.Contains(t, out, "--- PASS: TestResource/tenant/get", "the tenant contract ran")
	}
	return string(model)
}

const indexTest = `package course

import (
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestIndexesOfTheTable(t *testing.T) {
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	const table = "qt_idx_courses"
	db.Exec("DROP TABLE IF EXISTS " + table)
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS " + table) })
	require.NoError(t, db.Table(table).AutoMigrate(&Course{}))

	var rows []struct{ IndexName, ColumnName string }
	require.NoError(t, db.Raw("SELECT index_name, column_name FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? ORDER BY index_name, seq_in_index", table).Scan(&rows).Error)
	got := map[string]string{}
	for _, r := range rows {
		got[r.IndexName] += "," + r.ColumnName
	}
	var list []string
	for _, c := range got {
		list = append(list, strings.TrimPrefix(c, ","))
	}
	sort.Strings(list)
	assert.Equal(t, EXPECTED, list)
}
`

func TestMake_IndexesFitTheQueries(t *testing.T) {
	test := func(want string) map[string]string {
		return map[string]string{"index_test.go": strings.Replace(indexTest, "EXPECTED", want, 1)}
	}
	generateAndTest(t, Options{Name: "Course", Tenant: true, Fields: []string{"status:string:max=20,filter", "title:string:max=50,unique"}},
		"course", "Course", test(`[]string{"deleted_at", "id", "tenant_id,created_at", "tenant_id,status,created_at", "tenant_id,title"}`))
	generateAndTest(t, Options{Name: "Course", Fields: []string{"status:string:max=20,filter"}},
		"course", "Course", test(`[]string{"created_at", "deleted_at", "id", "status,created_at"}`))
}
