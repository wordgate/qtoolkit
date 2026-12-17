package gen

import (
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ns(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
func ni(n int64) sql.NullInt64   { return sql.NullInt64{Int64: n, Valid: true} }

// courses is what information_schema returned on MariaDB 11.8 for a table like it.
var courses = []column{
	{Name: "id", DataType: "bigint", ColumnType: "bigint(20) unsigned", Key: "PRI", Extra: "auto_increment"},
	{Name: "title", DataType: "varchar", ColumnType: "varchar(200)", Len: ni(200), Comment: "The title"},
	{Name: "note", DataType: "varchar", ColumnType: "varchar(20)", Nullable: true, Default: ns("NULL"), Len: ni(20)},
	{Name: "level", DataType: "enum", ColumnType: "enum('a','b')", Default: ns("'a'"), Len: ni(1)},
	{Name: "featured", DataType: "tinyint", ColumnType: "tinyint(1)", Default: ns("1")},
	{Name: "credits", DataType: "int", ColumnType: "int(11)", Default: ns("0")},
	{Name: "seats", DataType: "int", ColumnType: "int(10) unsigned", Nullable: true, Default: ns("NULL")},
	{Name: "body", DataType: "text", ColumnType: "text", Nullable: true, Default: ns("NULL"), Len: ni(65535)},
	{Name: "starts_at", DataType: "datetime", ColumnType: "datetime", Nullable: true, Default: ns("NULL")},
	{Name: "code", DataType: "varchar", ColumnType: "varchar(9)", Nullable: true, Default: ns("NULL"), Key: "UNI", Len: ni(9)},
	{Name: "created_at", DataType: "datetime", ColumnType: "datetime", Default: ns("current_timestamp()")},
	{Name: "updated_at", DataType: "datetime", ColumnType: "datetime", Default: ns("current_timestamp()")},
	{Name: "deleted_at", DataType: "datetime", ColumnType: "datetime", Nullable: true, Default: ns("NULL"), Key: "MUL"},
}

func fake(cols []column) func(string, string) ([]column, error) {
	return func(string, string) ([]column, error) { return cols, nil }
}

func fromTable(t *testing.T, name, table string, cols []column) (*model, error) {
	t.Helper()
	return buildFrom(Options{Name: name, Table: table}, fake(cols))
}

func TestFromTable_Mapping(t *testing.T) {
	m, err := fromTable(t, "Course", "courses", courses)
	require.NoError(t, err)
	assert.Empty(t, m.TableName, "gorm derives courses from Course")
	assert.True(t, m.HasCreatedAt)

	got := map[string]string{}
	for _, f := range m.Fields {
		got[f.Name] = f.GoType + " | " + f.Tag()
	}
	assert.Equal(t, map[string]string{
		"ID":        `uint64 | json:"id" gorm:"column:id;primaryKey;type:bigint(20) unsigned"`,
		"Title":     `string | json:"title" gorm:"column:title;type:varchar(200);not null" crud:"write" binding:"required,max=200"`,
		"Note":      `*string | json:"note" gorm:"column:note;type:varchar(20)" crud:"write" binding:"omitempty,max=20"`,
		"Level":     `string | json:"level" gorm:"column:level;type:enum('a','b');not null;default:a" crud:"write" binding:"oneof=a b"`,
		"Featured":  `*bool | json:"featured" gorm:"column:featured;type:tinyint(1);not null;default:true" crud:"write"`,
		"Credits":   `int | json:"credits" gorm:"column:credits;type:int(11);not null;default:0" crud:"write"`,
		"Seats":     `*uint | json:"seats" gorm:"column:seats;type:int(10) unsigned" crud:"write"`,
		"Body":      `*string | json:"body" gorm:"column:body;type:text" crud:"write"`,
		"StartsAt":  `*time.Time | json:"startsAt" gorm:"column:starts_at;type:datetime" crud:"write"`,
		"Code":      `*string | json:"code" gorm:"column:code;type:varchar(9);unique" crud:"write" binding:"omitempty,max=9"`,
		"CreatedAt": `time.Time | json:"createdAt" gorm:"column:created_at;type:datetime;not null;default:current_timestamp()"`,
		"UpdatedAt": `time.Time | json:"updatedAt" gorm:"column:updated_at;type:datetime;not null;default:current_timestamp()"`,
		"DeletedAt": `gorm.DeletedAt | json:"-" gorm:"column:deleted_at;type:datetime;index"`,
	}, got)
}

func TestFromTable_TableNameWhenGormWouldDiffer(t *testing.T) {
	m, err := fromTable(t, "Course", "course_v2", courses)
	require.NoError(t, err)
	assert.Equal(t, "course_v2", m.TableName)
	out, err := render("internal", m)
	require.NoError(t, err)
	assert.Contains(t, out[0].Content, `func (Course) TableName() string { return "course_v2" }`)
}

func TestFromTable_Errors(t *testing.T) {
	pk := column{Name: "id", DataType: "bigint", ColumnType: "bigint(20)", Key: "PRI", Extra: "auto_increment"}
	with := func(c ...column) []column { return append([]column{pk}, c...) }
	bad := []struct {
		name  string
		table string
		cols  []column
		want  string
	}{
		{"decimal", "courses", with(column{Name: "price", DataType: "decimal", ColumnType: "decimal(10,2)"}), "courses.price"},
		{"blob", "courses", with(column{Name: "pic", DataType: "blob", ColumnType: "blob"}), "courses.pic"},
		{"no pk", "courses", []column{{Name: "title", DataType: "varchar", ColumnType: "varchar(5)", Len: ni(5)}}, "primary key"},
		{"two pks", "courses", with(column{Name: "id2", DataType: "int", ColumnType: "int(11)", Key: "PRI"}), "primary key"},
		{"column name", "courses", with(column{Name: "a b", DataType: "int", ColumnType: "int(11)"}), "courses.a b"},
		{"column injection", "courses", with(column{Name: "x`;DROP", DataType: "int", ColumnType: "int(11)"}), "column"},
		{"tenant column", "courses", with(column{Name: "tenant_id", DataType: "bigint", ColumnType: "bigint(20)"}), "tenant"},
		{"table name", "courses; drop", with(), "table"},
		{"table backtick", "a`b", with(), "table"},
		{"reserved go name", "courses", with(column{Name: "table_name", DataType: "int", ColumnType: "int(11)"}), "reserved"},
		{"same go name", "courses", with(column{Name: "open_mode", DataType: "int", ColumnType: "int(11)"}, column{Name: "openMode", DataType: "int", ColumnType: "int(11)"}), "collides"},
		{"tenant primary key", "courses", []column{{Name: "tenant_id", DataType: "bigint", ColumnType: "bigint(20)", Key: "PRI"}}, "tenant"},
		{"secret primary key", "courses", []column{{Name: "token", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Key: "PRI"}}, "secret"},
		{"unsafe enum value", "courses", with(column{Name: "k", DataType: "enum", ColumnType: "enum('a','b`;x')"}), "courses.k"},
		{"type that is not on the list", "courses", with(column{Name: "k", DataType: "int", ColumnType: "int(11) zerofill"}), "courses.k"},
		{"unsafe default", "courses", with(column{Name: "q", DataType: "varchar", ColumnType: "varchar(10)", Len: ni(10), Default: ns("'it''s'")}), "courses.q"},
		{"backtick default", "courses", with(column{Name: "q", DataType: "varchar", ColumnType: "varchar(10)", Len: ni(10), Default: ns("'a`b'")}), "courses.q"},
		{"datetime pk", "courses", []column{{Name: "id", DataType: "datetime", ColumnType: "datetime", Key: "PRI"}}, "primary key"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			_, err := fromTable(t, "Course", c.table, c.cols)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}
}

// TestFromTable_DatabaseTextCannotInjectCode: names, comments and enum values
// come from the database; whatever they hold, the output is one type and no
// extra declaration or file-level text.
func TestFromTable_DatabaseTextCannotInjectCode(t *testing.T) {
	evil := "a'b`c\"d\n// injected\nfunc init() { panic(1) }\r\n/* x */ \u202e"
	cols := append([]column{}, courses...)
	cols[1].Comment = evil
	m, err := fromTable(t, "Course", "courses", cols)
	require.NoError(t, err)
	files, err := render("internal", m)
	require.NoError(t, err)

	fset := token.NewFileSet()
	for _, f := range files {
		file, err := parser.ParseFile(fset, f.Path, f.Content, parser.ParseComments)
		require.NoError(t, err, f.Path)
		for _, d := range file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok {
				assert.NotEqual(t, "init", fn.Name.Name, f.Path)
			}
		}
		for _, line := range strings.Split(f.Content, "\n") {
			assert.False(t, strings.HasPrefix(line, "func init"), line)
			assert.NotContains(t, line, "\u202e")
		}
	}
	assert.Contains(t, files[0].Content, "a'b`c\"d // injected func init() { panic(1) } /* x */", "the comment is one line")
}

func TestReadColumns_ErrorsNeverCarryTheDSN(t *testing.T) {
	secrets := []string{"s3cr3tpw", "qtprobeuser", "127.0.0.1:1"}
	_, err := readColumns("qtprobeuser:s3cr3tpw@tcp(127.0.0.1:1)/db", "courses")
	require.Error(t, err)
	for _, s := range secrets {
		assert.NotContains(t, err.Error(), s)
	}

	_, err = readColumns("qtprobeuser:s3cr3tpw@tcp(db.internal.example:3306)/proddb", "courses")
	require.Error(t, err)
	for _, s := range []string{"s3cr3tpw", "qtprobeuser", "db.internal.example", "proddb"} {
		assert.NotContains(t, err.Error(), s)
	}

	_, err = readColumns("not a dsn s3cr3tpw", "courses")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cr3tpw")

	if dsn := os.Getenv("QTOOLKIT_TEST_DSN"); dsn != "" {
		cfg, perr := mysql.ParseDSN(dsn)
		require.NoError(t, perr)
		user := cfg.User
		cfg.Passwd = "wrong-pw-zq81"
		_, err = readColumns(cfg.FormatDSN(), "courses")
		require.Error(t, err)
		for _, s := range []string{"wrong-pw-zq81", user, cfg.Addr} {
			assert.NotContains(t, err.Error(), s)
		}
		assert.False(t, errors.Is(err, mysql.ErrInvalidConn))
	}
}

// MariaDB cannot index more than 768 utf8mb4 characters, so a column that is
// longer keeps its length but loses the index rule, and says so.
func TestFromTable_LongIndexedColumnLosesItsIndex(t *testing.T) {
	cols := append([]column{}, courses...)
	cols = append(cols,
		column{Name: "slug", DataType: "varchar", ColumnType: "varchar(900)", Len: ni(900), Key: "UNI", Nullable: true, Default: ns("NULL")},
		column{Name: "tag", DataType: "varchar", ColumnType: "varchar(900)", Len: ni(900), Key: "MUL", Nullable: true, Default: ns("NULL")})
	m, err := fromTable(t, "Course", "courses", cols)
	require.NoError(t, err)
	for _, f := range m.Fields {
		if f.Column == "slug" || f.Column == "tag" {
			assert.NotContains(t, f.Tag(), "unique")
			assert.NotContains(t, f.Tag(), "index")
			assert.Contains(t, f.Tag(), "type:varchar(900)")
			assert.Contains(t, f.Comment, "768", f.Column)
		}
	}
}

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		if os.Getenv("CI") == "true" {
			t.Fatal("QTOOLKIT_TEST_DSN is not set")
		}
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	return dsn
}

// TestMake_FromTable reads a real table, generates from it, and runs the
// generated package's contract test.
func TestMake_FromTable(t *testing.T) {
	dsn := testDSN(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	const table = "qt_course_it"
	_, err = db.Exec("DROP TABLE IF EXISTS " + table)
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE " + table + ` (
		id bigint unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY,
		title varchar(200) NOT NULL COMMENT 'it''s a "title" with ` + "`ticks`" + `
// injected',
		note varchar(20) NULL,
		code varchar(30) NULL UNIQUE,
		level enum('a','b') NOT NULL DEFAULT 'a',
		featured tinyint(1) NOT NULL DEFAULT 1,
		credits int NOT NULL DEFAULT 0,
		seats int unsigned NULL,
		body text NULL,
		starts_at datetime NULL,
		created_at datetime NOT NULL DEFAULT current_timestamp(),
		updated_at datetime NOT NULL DEFAULT current_timestamp(),
		deleted_at datetime NULL,
		KEY idx_level (level))`)
	require.NoError(t, err)
	t.Cleanup(func() { db.Exec("DROP TABLE " + table) })

	model := generateAndTest(t, Options{Name: "Course", Table: table, DSN: dsn, Actions: []string{"publish"}}, "course", "Course", nil)
	for _, want := range []string{
		`func (Course) TableName() string { return "qt_course_it" }`,
		"Note", "*string", "Seats", "*uint", "Featured", "*bool", "StartsAt", "*time.Time",
		"// it's a \"title\" with `ticks` // injected",
	} {
		assert.Contains(t, model, want)
	}
	assert.NotContains(t, model, "\n// injected")
}

// A table can hold columns that must not travel to a client by default.
func TestFromTable_SecretLookingColumnsAreHidden(t *testing.T) {
	cols := append([]column{}, courses...)
	cols = append(cols,
		column{Name: "password_hash", DataType: "varchar", ColumnType: "varchar(60)", Len: ni(60)},
		column{Name: "signing_key", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Nullable: true, Default: ns("NULL")})
	m, err := fromTable(t, "Course", "courses", cols)
	require.NoError(t, err)
	n := 0
	for _, f := range m.Fields {
		if f.Column == "password_hash" || f.Column == "signing_key" {
			n++
			assert.True(t, f.Hidden)
			assert.Empty(t, f.Crud)
			assert.Empty(t, f.Binding)
			assert.Empty(t, f.Sample)
			assert.Contains(t, f.Tag(), `json:"-"`)
			assert.Contains(t, f.Comment, "hidden")
		}
	}
	assert.Equal(t, 2, n)
}

// migrateTest runs inside the generated package. AutoMigrate on a table that
// exists must leave its columns as they are, or the first deploy of a service
// built from --from-table rewrites a production table.
const migrateTest = `package course

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func snapshot(t *testing.T, db *gorm.DB, table string) []string {
	rows, err := db.Raw("SELECT column_name, column_type, is_nullable, IFNULL(column_default, '<none>'), extra FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? ORDER BY ordinal_position", table).Rows()
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, b, c, d, e string
		require.NoError(t, rows.Scan(&a, &b, &c, &d, &e))
		out = append(out, fmt.Sprintf("%s | %s | null=%s | default=%s | %s", a, b, c, d, e))
	}
	return out
}

func TestAutoMigrateLeavesTheTableAlone(t *testing.T) {
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	table := Course{}.TableName()
	before := snapshot(t, db, table)
	require.NotEmpty(t, before)
	require.NoError(t, db.AutoMigrate(&Course{}))
	assert.Equal(t, before, snapshot(t, db, table))
}
`

func TestMake_FromTable_AutoMigrateLeavesTheTableAlone(t *testing.T) {
	dsn := testDSN(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	const table = "qt_types_it"
	_, err = db.Exec("DROP TABLE IF EXISTS " + table)
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE " + table + ` (
		id bigint unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY,
		tiny tinyint NOT NULL DEFAULT 3,
		small smallint NULL,
		med mediumint unsigned NOT NULL DEFAULT 0,
		i int NOT NULL DEFAULT 0,
		big bigint NULL,
		flag tinyint(1) NOT NULL DEFAULT 1,
		c char(3) NOT NULL DEFAULT 'abc',
		v varchar(50) NOT NULL DEFAULT 'x',
		vn varchar(255) NULL,
		tt tinytext NULL,
		tx text NULL,
		mt mediumtext NULL,
		lt longtext NULL,
		e enum('a','b') NOT NULL DEFAULT 'a',
		en enum('x','y','z') NULL,
		d date NULL,
		dt datetime NULL,
		dt3 datetime(3) NULL,
		ts timestamp NULL DEFAULT NULL,
		created_at datetime NOT NULL DEFAULT current_timestamp(),
		updated_at datetime NOT NULL DEFAULT current_timestamp(),
		deleted_at datetime NULL)`)
	require.NoError(t, err)
	t.Cleanup(func() { db.Exec("DROP TABLE " + table) })

	generateAndTest(t, Options{Name: "Course", Table: table, DSN: dsn}, "course", "Course",
		map[string]string{"migrate_test.go": migrateTest})
}
