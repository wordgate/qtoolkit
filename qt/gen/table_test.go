package gen

import (
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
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
	{Name: "code", DataType: "varchar", ColumnType: "varchar(9)", Nullable: true, Default: ns("NULL"), Len: ni(9)},
	{Name: "created_at", DataType: "datetime", ColumnType: "datetime", Default: ns("current_timestamp()")},
	{Name: "updated_at", DataType: "datetime", ColumnType: "datetime", Default: ns("current_timestamp()")},
	{Name: "deleted_at", DataType: "datetime", ColumnType: "datetime", Nullable: true, Default: ns("NULL")},
}

func fromTable(t *testing.T, name, table string, cols []column, indexes ...index) (*model, error) {
	t.Helper()
	return buildFrom(Options{Name: name, Table: table, Writable: writable(cols)}, func(string, string) (*tableInfo, error) {
		return &tableInfo{Columns: cols, Indexes: indexes}, nil
	})
}

// writable are the columns of cols that a caller may name as writable.
func writable(cols []column) (names []string) {
	for _, c := range cols {
		if !slices.Contains(standard, c.Name) && !secretName.MatchString(c.Name) && !secretName.MatchString(snake(c.Name)) && c.Extra != "auto_increment" {
			names = append(names, c.Name)
		}
	}
	return names
}

// A column nobody named stays read-only: is_admin must not become writable
// because somebody forgot to remove a tag.
func TestFromTable_ColumnsAreReadOnlyUnlessNamed(t *testing.T) {
	build := func(names ...string) (*model, error) {
		cols := append([]column{
			{Name: "is_admin", DataType: "tinyint", ColumnType: "tinyint(1)", Default: ns("0")},
			{Name: "kind", DataType: "enum", ColumnType: "enum('x','y')", Len: ni(1)},
			{Name: "api_key", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40)},
		}, courses...)
		return buildFrom(Options{Name: "Course", Table: "courses", Writable: names}, func(string, string) (*tableInfo, error) {
			return &tableInfo{Columns: cols}, nil
		})
	}
	m, err := build("title")
	require.NoError(t, err)
	for _, f := range m.Fields {
		if f.Column == "title" {
			assert.Contains(t, f.Tag(), `crud:"write" binding:"required,max=200"`)
			continue
		}
		assert.Empty(t, f.Crud, f.Column)
		assert.Empty(t, f.Binding, f.Column)
		if f.Column == "kind" {
			assert.NotEmpty(t, f.Sample, "the factory still fills a NOT NULL column")
			assert.Contains(t, f.Comment, "beforeSave", "nobody sets it otherwise")
		}
	}

	for name, want := range map[string]string{
		"titel": "no such column", "id": "cannot be writable", "created_at": "cannot be writable", "api_key": "cannot be writable",
	} {
		_, err := build("title", name)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "courses."+name)
		assert.Contains(t, err.Error(), want)
	}

	_, err = buildFrom(Options{Name: "Course", Fields: []string{"title:string"}, Writable: []string{"title"}}, readTable)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writable")
}

var codeIndex = index{Name: "code", Unique: true, Cols: []string{"code"}}

func TestFromTable_Mapping(t *testing.T) {
	m, err := fromTable(t, "Course", "courses", courses, codeIndex)
	require.NoError(t, err)
	assert.Empty(t, m.TableName, "gorm derives courses from Course")
	assert.True(t, m.HasCreatedAt)

	got := map[string]string{}
	for _, f := range m.Fields {
		got[f.Name] = f.GoType + " | " + f.Tag()
	}
	assert.Equal(t, map[string]string{
		"ID":        `uint64 | json:"id" gorm:"column:id;primaryKey;type:bigint(20) unsigned"`,
		"Title":     `string | json:"title" gorm:"column:title;type:varchar(200);not null;comment:The title" crud:"write" binding:"required,max=200"`,
		"Note":      `*string | json:"note" gorm:"column:note;type:varchar(20)" crud:"write" binding:"omitempty,max=20"`,
		"Level":     `string | json:"level" gorm:"column:level;type:enum('a','b');not null;default:a" crud:"write" binding:"oneof=a b"`,
		"Featured":  `*bool | json:"featured" gorm:"column:featured;type:tinyint(1);not null;default:true" crud:"write"`,
		"Credits":   `int | json:"credits" gorm:"column:credits;type:int(11);not null;default:0" crud:"write"`,
		"Seats":     `*uint | json:"seats" gorm:"column:seats;type:int(10) unsigned" crud:"write"`,
		"Body":      `*string | json:"body" gorm:"column:body;type:text" crud:"write"`,
		"StartsAt":  `*time.Time | json:"startsAt" gorm:"column:starts_at;type:datetime" crud:"write"`,
		"Code":      `*string | json:"code" gorm:"column:code;type:varchar(9);uniqueIndex:code" crud:"write" binding:"omitempty,max=9"`,
		"CreatedAt": `time.Time | json:"createdAt" gorm:"column:created_at;type:datetime;not null;default:current_timestamp()"`,
		"UpdatedAt": `time.Time | json:"updatedAt" gorm:"column:updated_at;type:datetime;not null;default:current_timestamp()"`,
		"DeletedAt": `gorm.DeletedAt | json:"-" gorm:"column:deleted_at;type:datetime"`,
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
		{"table name", "courses; drop", with(), "table"},
		{"table backtick", "a`b", with(), "table"},
		{"reserved go name", "courses", with(column{Name: "table_name", DataType: "int", ColumnType: "int(11)"}), "reserved"},
		{"same go name", "courses", with(column{Name: "open_mode", DataType: "int", ColumnType: "int(11)"}, column{Name: "openMode", DataType: "int", ColumnType: "int(11)"}), "collides"},
		{"tenant primary key", "courses", []column{{Name: "tenant_id", DataType: "bigint", ColumnType: "bigint(20)", Key: "PRI"}}, "tenant"},
		{"secret primary key", "courses", []column{{Name: "token", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Key: "PRI"}}, "secret"},
		{"unsafe enum value", "courses", with(column{Name: "k", DataType: "enum", ColumnType: "enum('a','b`;x')"}), "courses.k"},
		{"type that is not on the list", "courses", with(column{Name: "k", DataType: "int", ColumnType: "int(11) zerofill"}), "courses.k"},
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

func TestReadTable_ErrorsNeverCarryTheDSN(t *testing.T) {
	secrets := []string{"s3cr3tpw", "qtprobeuser", "127.0.0.1:1"}
	_, err := readTable("qtprobeuser:s3cr3tpw@tcp(127.0.0.1:1)/db", "courses")
	require.Error(t, err)
	for _, s := range secrets {
		assert.NotContains(t, err.Error(), s)
	}

	_, err = readTable("qtprobeuser:s3cr3tpw@tcp(db.internal.example:3306)/proddb", "courses")
	require.Error(t, err)
	for _, s := range []string{"s3cr3tpw", "qtprobeuser", "db.internal.example", "proddb"} {
		assert.NotContains(t, err.Error(), s)
	}

	_, err = readTable("not a dsn s3cr3tpw", "courses")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cr3tpw")

	if dsn := os.Getenv("QTOOLKIT_TEST_DSN"); dsn != "" {
		cfg, perr := mysql.ParseDSN(dsn)
		require.NoError(t, perr)
		user := cfg.User
		cfg.Passwd = "wrong-pw-zq81"
		_, err = readTable(cfg.FormatDSN(), "courses")
		require.Error(t, err)
		for _, s := range []string{"wrong-pw-zq81", user, cfg.Addr} {
			assert.NotContains(t, err.Error(), s)
		}
		assert.False(t, errors.Is(err, mysql.ErrInvalidConn))
	}
}

func TestFromTable_IndexesAndComments(t *testing.T) {
	cols := []column{
		{Name: "id", DataType: "bigint", ColumnType: "bigint(20)", Key: "PRI", Extra: "auto_increment"},
		{Name: "grp", DataType: "int", ColumnType: "int(11)", Default: ns("0"), Comment: "课程分组 it's"},
		{Name: "slug", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Default: ns("''")},
	}
	m, err := fromTable(t, "Course", "courses", cols,
		index{Name: "by_grp", Cols: []string{"grp"}},
		index{Name: "grp_slug", Cols: []string{"grp", "slug"}},
		index{Name: "uniq_grp_slug", Unique: true, Cols: []string{"grp", "slug"}})
	require.NoError(t, err)
	assert.Empty(t, m.Warnings)
	got := map[string]string{}
	for _, f := range m.Fields {
		got[f.Name] = f.Tag()
	}
	assert.Equal(t, `json:"grp" gorm:"column:grp;type:int(11);not null;default:0;comment:课程分组 it's;index:by_grp;index:grp_slug,priority:1;uniqueIndex:uniq_grp_slug,priority:1" crud:"write"`, got["Grp"])
	assert.Equal(t, `json:"slug" gorm:"column:slug;type:varchar(40);not null;default:'';index:grp_slug,priority:2;uniqueIndex:uniq_grp_slug,priority:2" crud:"write" binding:"max=40"`, got["Slug"])
}

// What the model cannot say, AutoMigrate would change: the model says so.
func TestFromTable_WhatCannotBeWrittenIsReported(t *testing.T) {
	cols := []column{
		{Name: "id", DataType: "bigint", ColumnType: "bigint(20)", Key: "PRI", Extra: "auto_increment"},
		{Name: "a", DataType: "varchar", ColumnType: "varchar(10)", Len: ni(10), Comment: "x; y"},
		{Name: "b", DataType: "varchar", ColumnType: "varchar(10)", Len: ni(10), Comment: "say \"hi\" `now`"},
		{Name: "c", DataType: "varchar", ColumnType: "varchar(36)", Len: ni(36), Default: ns("uuid()")},
		{Name: "d", DataType: "varchar", ColumnType: "varchar(10)", Len: ni(10), Default: ns("'it''s'")},
		{Name: "touched", DataType: "datetime", ColumnType: "datetime", Default: ns("current_timestamp()"), Extra: "on update current_timestamp()"},
		{Name: "e", DataType: "varchar", ColumnType: "varchar(900)", Len: ni(900), Nullable: true, Default: ns("NULL")},
		{Name: "f", DataType: "int", ColumnType: "int(11)", Default: ns("0")},
	}
	m, err := fromTable(t, "Course", "courses", cols,
		index{Name: "e_prefix", Cols: []string{"e"}, Bad: "the index covers a column prefix"},
		index{Name: "f desc", Cols: []string{"f"}, Bad: "the index name is not letters, digits and _"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"courses.a: the column comment cannot be written into a tag",
		"courses.b: the column comment cannot be written into a tag",
		"courses.c: the default value cannot be written into a tag",
		"courses.d: the default value cannot be written into a tag",
	}, m.Warnings)
	for _, f := range m.Fields {
		if f.Column == "e" || f.Column == "f" {
			assert.NotContains(t, f.Tag(), "ndex", "an index that cannot be written is left out")
		}
	}

	files, err := render("internal", m)
	require.NoError(t, err)
	assert.Contains(t, files[0].Content, "// DO NOT run AutoMigrate on this table")
	assert.Contains(t, files[0].Content, "//   - courses.c: the default value cannot be written into a tag")
	assert.NotContains(t, files[0].Content, "uuid", "text from the database stays out of the file")

	clean, err := fromTable(t, "Course", "courses", cols[:1])
	require.NoError(t, err)
	files, err = render("internal", clean)
	require.NoError(t, err)
	assert.NotContains(t, files[0].Content, "DO NOT")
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
		KEY idx_level (level), KEY idx_created (created_at))`)
	require.NoError(t, err)
	t.Cleanup(func() { db.Exec("DROP TABLE " + table) })

	model := generateAndTest(t, Options{Name: "Course", Table: table, DSN: dsn, Actions: []string{"publish"},
		Writable: []string{"title", "note", "code", "level", "featured", "credits", "seats", "body", "starts_at"}}, "course", "Course", nil)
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
		column{Name: "sign_key", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Nullable: true, Default: ns("NULL")},
		column{Name: "apikey", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Nullable: true, Default: ns("NULL")},
		column{Name: "stripeApiKey", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Nullable: true, Default: ns("NULL")},
		column{Name: "signingKey", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Nullable: true, Default: ns("NULL")},
		column{Name: "api_keys", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Nullable: true, Default: ns("NULL")},
		column{Name: "stripe_apikey", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Nullable: true, Default: ns("NULL")})
	m, err := fromTable(t, "Course", "courses", cols)
	require.NoError(t, err)
	n := 0
	for _, f := range m.Fields {
		if slices.Contains([]string{"password_hash", "sign_key", "apikey", "stripeApiKey", "signingKey", "api_keys", "stripe_apikey"}, f.Column) {
			n++
			assert.True(t, f.Hidden)
			assert.Empty(t, f.Crud)
			assert.Empty(t, f.Binding)
			assert.Empty(t, f.Sample)
			assert.Contains(t, f.Tag(), `json:"-"`)
			assert.Contains(t, f.Comment, "hidden")
		}
	}
	assert.Equal(t, 7, n)
}

// migrateTest runs inside the generated package. AutoMigrate on a table that
// exists must leave it as it is, or the first deploy of a service built from
// --from-table rewrites a production table. SHOW CREATE TABLE says it all,
// except the next AUTO_INCREMENT value.
const migrateTest = `package course

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func ddl(t *testing.T, db *gorm.DB, table string) string {
	var name, create string
	require.NoError(t, db.Raw("SHOW CREATE TABLE §" + table + "§").Row().Scan(&name, &create))
	return regexp.MustCompile(" AUTO_INCREMENT=[0-9]+").ReplaceAllString(create, "")
}

func TestAutoMigrateLeavesTheTableAlone(t *testing.T) {
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	table := Course{}.TableName()
	before := ddl(t, db, table)
	require.NoError(t, db.AutoMigrate(&Course{}))
	assert.Equal(t, before, ddl(t, db, table))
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
		i int NOT NULL DEFAULT 0 COMMENT '课程数量 it''s',
		big bigint NULL,
		flag tinyint(1) NOT NULL DEFAULT 1,
		c char(3) NOT NULL DEFAULT 'abc',
		v varchar(50) NOT NULL DEFAULT 'x',
		vn varchar(255) NULL,
		empty varchar(20) NOT NULL DEFAULT '',
		bin varchar(20) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT 'b',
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
		grp int NOT NULL DEFAULT 0,
		slug varchar(40) NOT NULL DEFAULT 's',
		created_at datetime NOT NULL DEFAULT current_timestamp(),
		updated_at datetime NOT NULL DEFAULT current_timestamp(),
		deleted_at datetime NULL,
		KEY by_grp (grp),
		UNIQUE KEY uniq_slug (slug),
		KEY grp_slug (grp, slug),
		UNIQUE KEY uniq_grp_c (grp, c),
		KEY idx_deleted (deleted_at), KEY idx_created (created_at))`)
	require.NoError(t, err)
	t.Cleanup(func() { db.Exec("DROP TABLE " + table) })

	generateAndTest(t, Options{Name: "Course", Table: table, DSN: dsn, Writable: strings.Fields("tiny small med i big flag c v vn empty bin tt tx mt lt e en d dt dt3 ts grp slug")}, "course", "Course",
		map[string]string{"migrate_test.go": strings.ReplaceAll(migrateTest, "§", "`")})
}

// The warnings are true, and only they: GORM changes the table for a comment
// or a default it cannot read, and leaves ON UPDATE and a prefix index alone.
// (Measured on MariaDB 11.8 and 10.6.)
func TestMake_FromTable_WarnedColumnsAreReallyChanged(t *testing.T) {
	dsn := testDSN(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	for name, c := range map[string]struct {
		column  string
		changes bool
	}{
		"expression":  {"token_id varchar(36) NOT NULL DEFAULT uuid()", true},
		"odd_comment": {"note varchar(10) NULL COMMENT 'a;b'", true},
		"on_update":   {"touched datetime NOT NULL DEFAULT current_timestamp() ON UPDATE current_timestamp()", false},
		"prefix":      {"long_text varchar(400) NULL, KEY long_prefix (long_text(20))", false},
	} {
		t.Run(name, func(t *testing.T) {
			table := "qt_warn_" + name
			_, err := db.Exec("DROP TABLE IF EXISTS " + table)
			require.NoError(t, err)
			_, err = db.Exec("CREATE TABLE " + table + " (id bigint unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY, " + c.column + ")")
			require.NoError(t, err)
			t.Cleanup(func() { db.Exec("DROP TABLE " + table) })

			test := strings.ReplaceAll(migrateTest, "§", "`")
			if c.changes {
				test = strings.Replace(test, "assert.Equal(t, before", "assert.NotEqual(t, before", 1)
			}
			model := generateAndTest(t, Options{Name: "Course", Table: table, DSN: dsn}, "course", "Course",
				map[string]string{"migrate_test.go": test})
			assert.Equal(t, c.changes, strings.Contains(model, "DO NOT run AutoMigrate"))
		})
	}
}

var tenantCols = []column{
	{Name: "id", DataType: "bigint", ColumnType: "bigint(20) unsigned", Key: "PRI", Extra: "auto_increment"},
	{Name: "tenant_id", DataType: "bigint", ColumnType: "bigint(20) unsigned"},
	{Name: "slug", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40)},
	{Name: "code", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Default: ns("''")},
}

// A tenant_id column makes a tenant resource, flag or not.
func TestFromTable_TenantColumn(t *testing.T) {
	m, err := fromTable(t, "Course", "courses", tenantCols,
		index{Name: "uniq_tenant_slug", Unique: true, Cols: []string{"tenant_id", "slug"}},
		index{Name: "uniq_code", Unique: true, Cols: []string{"code"}})
	require.NoError(t, err)
	assert.True(t, m.Tenant)
	assert.Equal(t, "uint64", m.TenantType)
	for _, f := range m.Fields {
		if f.Name == "TenantID" {
			assert.Equal(t, `json:"-" gorm:"column:tenant_id;type:bigint(20) unsigned;not null;uniqueIndex:uniq_tenant_slug,priority:1"`, f.Tag())
			assert.Empty(t, f.Crud)
		}
	}
	assert.Equal(t, []string{"courses.code (uniq_code)"}, m.TenantWarnings, "only the unique index without tenant_id")
	assert.Empty(t, m.Warnings)

	files, err := render("internal", m)
	require.NoError(t, err)
	assert.Contains(t, files[0].Content, "learn that another tenant holds a value")
	assert.Contains(t, files[0].Content, "//   - courses.code (uniq_code)")
	assert.Contains(t, files[4].Content, "crudtest.Tenants(uint64(1), uint64(2))")
}

func TestFromTable_TenantIDTypes(t *testing.T) {
	text := []column{tenantCols[0], {Name: "tenant_id", DataType: "varchar", ColumnType: "varchar(36)", Len: ni(36)}}
	m, err := fromTable(t, "Course", "courses", text)
	require.NoError(t, err)
	files, err := render("internal", m)
	require.NoError(t, err)
	assert.Contains(t, files[4].Content, `crudtest.Tenants("a", "b")`)

	for name, c := range map[string]column{
		"nullable": {Name: "tenant_id", DataType: "bigint", ColumnType: "bigint(20)", Nullable: true, Default: ns("NULL")},
		"decimal":  {Name: "tenant_id", DataType: "decimal", ColumnType: "decimal(10,2)"},
		"datetime": {Name: "tenant_id", DataType: "datetime", ColumnType: "datetime"},
	} {
		_, err := fromTable(t, "Course", "courses", []column{tenantCols[0], c})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "courses.tenant_id", name)
	}
}

func TestFromTable_TenantFlagNeedsTheColumn(t *testing.T) {
	_, err := buildFrom(Options{Name: "Course", Table: "courses", Tenant: true}, func(string, string) (*tableInfo, error) {
		return &tableInfo{Columns: courses}, nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tenant_id")
}

func TestMake_FromTable_TenantTable(t *testing.T) {
	dsn := testDSN(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	const table = "qt_tenant_it"
	_, err = db.Exec("DROP TABLE IF EXISTS " + table)
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE " + table + ` (
		id bigint unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY,
		tenant_id bigint unsigned NOT NULL,
		slug varchar(40) NOT NULL,
		code varchar(40) NOT NULL DEFAULT 'c',
		created_at datetime NOT NULL DEFAULT current_timestamp(),
		updated_at datetime NOT NULL DEFAULT current_timestamp(),
		UNIQUE KEY uniq_tenant_slug (tenant_id, slug),
		UNIQUE KEY uniq_code (code),
		KEY idx_created (tenant_id, created_at))`)
	require.NoError(t, err)
	t.Cleanup(func() { db.Exec("DROP TABLE " + table) })

	model := generateAndTest(t, Options{Name: "Course", Table: table, DSN: dsn, Writable: []string{"slug", "code"}}, "course", "Course",
		map[string]string{"migrate_test.go": strings.ReplaceAll(migrateTest, "§", "`")})
	assert.Contains(t, model, "TenantID")
	assert.Contains(t, model, "//   - qt_tenant_it.code (uniq_code)")
}

// A key the client chooses is global: a create that repeats another tenant's
// key is a 409 that tells it the key exists.
func TestFromTable_TenantTableWithANaturalKeyWarns(t *testing.T) {
	cols := []column{
		{Name: "slug", DataType: "varchar", ColumnType: "varchar(40)", Len: ni(40), Key: "PRI"},
		{Name: "tenant_id", DataType: "bigint", ColumnType: "bigint(20)"},
	}
	m, err := fromTable(t, "Course", "courses", cols)
	require.NoError(t, err)
	assert.Equal(t, []string{"courses.slug (PRIMARY, chosen by the client)"}, m.TenantWarnings)
}

// The decision to serve from the guarded handle does not depend on whether the
// files are new: a second run says the same.
func TestMake_FromTable_TenantIsKnownOnTheSecondRunToo(t *testing.T) {
	dsn := testDSN(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	const table = "qt_tenant_twice"
	_, err = db.Exec("DROP TABLE IF EXISTS " + table)
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE " + table + " (id bigint unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY, tenant_id bigint unsigned NOT NULL, title varchar(20) NOT NULL)")
	require.NoError(t, err)
	t.Cleanup(func() { db.Exec("DROP TABLE " + table) })

	root := t.TempDir()
	for _, status := range []string{"created", "exists"} {
		files, err := Make(root, Options{Name: "Course", Table: table, DSN: dsn})
		require.NoError(t, err)
		for _, f := range files {
			assert.Equal(t, status, f.Status)
			assert.True(t, f.Tenant, f.Path)
		}
	}
}

func TestFromTable_MissingIndexesAreListed(t *testing.T) {
	m, err := fromTable(t, "Course", "courses", courses)
	require.NoError(t, err)
	assert.Equal(t, []string{"CREATE INDEX idx_courses_created_at ON courses (created_at)"}, m.MissingIndexes)
	files, err := render("internal", m)
	require.NoError(t, err)
	assert.Contains(t, files[0].Content, "//\tCREATE INDEX idx_courses_created_at ON courses (created_at)")

	m, err = fromTable(t, "Course", "courses", courses, index{Name: "c", Cols: []string{"created_at", "id"}})
	require.NoError(t, err)
	assert.Empty(t, m.MissingIndexes, "an index that starts with the column is enough")

	m, err = fromTable(t, "Course", "courses", tenantCols2(), index{Name: "t", Cols: []string{"tenant_id"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"CREATE INDEX idx_courses_created_at ON courses (tenant_id, created_at)"}, m.MissingIndexes, "tenant_id alone is not enough")

	m, err = fromTable(t, "Course", "courses", tenantCols2(), index{Name: "t", Cols: []string{"tenant_id", "created_at"}})
	require.NoError(t, err)
	assert.Empty(t, m.MissingIndexes)
}

func tenantCols2() []column {
	return append(slices.Clone(courses), column{Name: "tenant_id", DataType: "bigint", ColumnType: "bigint(20) unsigned"})
}
