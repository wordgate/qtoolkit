package gen

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-sql-driver/mysql"
)

// column is a row of information_schema.columns. Observed on MariaDB 11.8.9
// (2026-12-17): a string default is quoted with ” for a quote; a nullable
// column without default has the text NULL; a NOT NULL column without default
// has a SQL NULL; numbers are bare; datetime defaults are expressions such as
// current_timestamp(); json is longtext; widths show (tinyint(1), int(11)).
type column struct {
	Name, DataType, ColumnType, Key, Extra, Comment string
	Nullable                                        bool
	Default                                         sql.NullString
	Len                                             sql.NullInt64
}

// standard are the columns whose reserved Go names are the generator's own.
var standard = []string{"id", "created_at", "updated_at", "deleted_at", "tenant_id"}

var secretName = regexp.MustCompile(`(?i)password|passwd|passcode|passphrase|secret|token|hash|salt|private|credential|recovery|backup_?code|(^|_)(pwd|pin|otp|totp|mfa|seed|cvv|ssn|key)($|_)|_key$`)

var (
	identRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	tableRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	enumRe     = regexp.MustCompile(`^enum\(('[^']*')(,'[^']*')*\)$`)
	enumItemRe = regexp.MustCompile(`'([^']*)'`)
)

// readColumns reads the columns of table from the database at dsn. Errors never
// carry the DSN, the user, the password or the address.
func readColumns(dsn, table string) (cols []column, err error) {
	if !tableRe.MatchString(table) {
		return nil, fmt.Errorf("table %q: want letters, digits and _", table)
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("database.dsn is not a valid MySQL DSN")
	}
	cfg.Timeout = 10 * time.Second
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, safeError(table, err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT column_name, data_type, column_type, is_nullable, column_default,
		column_key, extra, character_maximum_length, column_comment
		FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ?
		ORDER BY ordinal_position`, table)
	if err != nil {
		return nil, safeError(table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var c column
		var nullable string
		if err := rows.Scan(&c.Name, &c.DataType, &c.ColumnType, &nullable, &c.Default, &c.Key, &c.Extra, &c.Len, &c.Comment); err != nil {
			return nil, safeError(table, err)
		}
		c.Nullable = nullable == "YES"
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, safeError(table, err)
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("table %s: not found in the database of database.dsn", table)
	}
	return cols, nil
}

// safeError says what kind of failure it was and nothing the driver put in its
// text, which can hold the user, the host and the database name.
func safeError(table string, err error) error {
	var me *mysql.MySQLError
	var ne net.Error
	switch {
	case errors.As(err, &me):
		return fmt.Errorf("read table %s: the database answered with error %d", table, me.Number)
	case errors.As(err, &ne), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("read table %s: cannot reach the database of database.dsn", table)
	default:
		return fmt.Errorf("read table %s: the database could not be read", table)
	}
}

// fromColumns builds the model of table. Names, defaults and comments come from
// the database, so each is checked before it reaches Go source.
func fromColumns(m *model, table string, cols []column) error {
	if !tableRe.MatchString(table) {
		return fmt.Errorf("table %q: want letters, digits and _", table)
	}
	if tableName(m.Name) != table {
		m.TableName = table
	}
	m.Path = table
	m.Fields = nil
	pks := 0
	seen := map[string]string{}
	for _, c := range cols {
		where := table + "." + c.Name
		if !identRe.MatchString(c.Name) {
			return fmt.Errorf("column %s: want letters, digits and _, starting with a letter", where)
		}
		f, err := fromColumn(c)
		if err != nil {
			return fmt.Errorf("column %s: %w", where, err)
		}
		if slices.Contains(reserved, f.Name) && !slices.Contains(standard, c.Name) {
			return fmt.Errorf("column %s: the Go name %s is reserved", where, f.Name)
		}
		keys := []string{"name " + f.Name}
		if !f.Hidden {
			keys = append(keys, "json "+f.JSON)
		}
		for _, k := range keys {
			if other, dup := seen[k]; dup {
				return fmt.Errorf("column %s: collides with column %s", where, other)
			}
			seen[k] = c.Name
		}
		if c.Key == "PRI" {
			pks++
		}
		if c.Name == "created_at" {
			m.HasCreatedAt = true
		}
		m.Fields = append(m.Fields, *f)
	}
	if pks != 1 {
		return fmt.Errorf("table %s: needs exactly one primary key column, has %d", table, pks)
	}
	return nil
}

// Written into the model so that AutoMigrate on the existing table changes
// nothing: GORM would otherwise pick a column type from the Go type.
var columnTypes = []*regexp.Regexp{
	regexp.MustCompile(`^(tinyint|smallint|mediumint|int|bigint)(\(\d{1,3}\))?( unsigned)?$`),
	regexp.MustCompile(`^(varchar|char)\(\d{1,5}\)$`),
	regexp.MustCompile(`^(tinytext|text|mediumtext|longtext)$`),
	regexp.MustCompile(`^(datetime|timestamp)(\(\d\))?$|^date$`),
}

// timeDefault is the one datetime default that can be written into a tag.
var timeDefault = regexp.MustCompile(`^current_timestamp(\(\d?\))?$`)

func columnType(c column) (string, error) {
	ct := strings.ToLower(c.ColumnType)
	for _, re := range columnTypes {
		if re.MatchString(ct) {
			return ct, nil
		}
	}
	if enumRe.MatchString(c.ColumnType) { // values keep their case
		for _, m := range enumItemRe.FindAllStringSubmatch(c.ColumnType, -1) {
			if m[1] == "" || !safeValue.MatchString(m[1]) {
				return "", fmt.Errorf("enum value %q holds characters other than letters, digits and _ . -", m[1])
			}
		}
		return c.ColumnType, nil
	}
	return "", fmt.Errorf("unsupported type %s", c.ColumnType)
}

func fromColumn(c column) (*Field, error) {
	f := &Field{Name: pascal(c.Name), Column: c.Name, JSON: words(c.Name), Comment: cleanComment(c.Comment)}
	if c.Name == "tenant_id" {
		return nil, errors.New("tenant rows need the tenant guard, which qt does not generate yet; drop the column from the model by hand or wait for --tenant")
	}
	secret := secretName.MatchString(c.Name)
	if secret && c.Key == "PRI" {
		return nil, errors.New("the primary key looks like a secret: it would appear in URLs and responses; rename it or generate this model by hand")
	}
	ct, err := columnType(c)
	if err != nil {
		return nil, err
	}
	typeTag := "type:" + ct
	unsigned := strings.Contains(c.ColumnType, "unsigned")

	// kind is the grammar type the column maps to.
	var kind, goType string
	switch c.DataType {
	case "varchar", "char":
		kind, goType = "string", "string"
	case "text", "tinytext", "mediumtext", "longtext":
		kind, goType = "text", "string"
	case "enum":
		kind, goType = "string", "string"
	case "tinyint":
		if c.ColumnType == "tinyint(1)" {
			kind, goType = "bool", "bool"
			break
		}
		fallthrough
	case "smallint", "mediumint", "int":
		kind, goType = "int", "int"
		if unsigned {
			goType = "uint"
		}
	case "bigint":
		kind, goType = "int", "int64"
		if unsigned {
			goType = "uint64"
		}
	case "datetime", "timestamp", "date":
		kind, goType = "time", "time.Time"
	default:
		return nil, fmt.Errorf("unsupported type %s", c.ColumnType)
	}

	switch c.Name {
	case "created_at", "updated_at", "deleted_at":
		if kind != "time" {
			return nil, fmt.Errorf("%s must be a datetime", c.Name)
		}
		f.GoType = "time.Time"
		f.Gorm = append(f.Gorm, typeTag)
		if !c.Nullable {
			f.Gorm = append(f.Gorm, "not null")
		}
		if d := strings.ToLower(c.Default.String); c.Default.Valid && timeDefault.MatchString(d) {
			f.Gorm = append(f.Gorm, "default:"+d)
		}
		if c.Name == "deleted_at" {
			f.GoType, f.Hidden = "gorm.DeletedAt", true
			f.Gorm = append(f.Gorm, "index")
		}
		return f, nil
	}

	def, hasDef, err := defaultOf(c, kind)
	if err != nil {
		return nil, err
	}
	var oneof []string
	if c.DataType == "enum" {
		for _, m := range enumItemRe.FindAllStringSubmatch(c.ColumnType, -1) {
			oneof = append(oneof, m[1])
		}
	}

	if c.Key == "PRI" {
		if kind != "string" && kind != "int" {
			return nil, errors.New("a primary key must be a string or integer")
		}
		f.GoType = goType
		f.Gorm = append(f.Gorm, "primaryKey", typeTag)
		if strings.Contains(c.Extra, "auto_increment") {
			return f, nil
		}
		f.Gorm = append(f.Gorm, "autoIncrement:false")
		f.Crud = "create"
		f.Sample = sample(kindType(c, kind, goType), false, oneof, nil, lenPtr(c), true)
		return f, nil
	}

	pointer := c.Nullable
	f.Gorm = append(f.Gorm, typeTag)
	if !c.Nullable {
		f.Gorm = append(f.Gorm, "not null")
		if kind != "string" && kind != "text" && hasDef && !zeroDefault(def) {
			pointer = true
		}
	}
	if hasDef && def != "" {
		f.Gorm = append(f.Gorm, "default:"+def)
	}
	switch n := lenPtr(c); {
	case c.Key != "" && c.Key != "PRI" && n != nil && *n > 768:
		f.Comment = strings.TrimSpace(f.Comment + " (the database indexes this column; the rule is left out because MariaDB cannot index more than 768 characters)")
	case c.Key == "UNI":
		f.Gorm = append(f.Gorm, "unique")
		f.Unique = true
	case c.Key == "MUL":
		f.Gorm = append(f.Gorm, "index")
	}

	f.GoType = goType
	if secret {
		// Not readable and not writable until the developer decides.
		f.Hidden = true
		f.Comment = strings.TrimSpace(f.Comment + " (hidden: the name looks like a secret; add a crud tag to expose it)")
		if c.Nullable {
			f.GoType = "*" + goType
		}
		return f, nil
	}
	f.Crud = "write"
	if pointer {
		f.GoType = "*" + goType
	}

	if kind == "string" || kind == "text" {
		var parts []string
		if !c.Nullable && !hasDef {
			parts = append(parts, "required")
		}
		if n := lenPtr(c); n != nil {
			parts = append(parts, "max="+strconv.Itoa(*n))
		}
		if oneof != nil {
			parts = append(parts, "oneof="+strings.Join(oneof, " "))
		}
		if c.Nullable && len(parts) > 0 {
			parts = append([]string{"omitempty"}, parts...)
		}
		f.Binding = parts
	}
	f.Sample = sample(kindType(c, kind, goType), pointer, oneof, nil, lenPtr(c), f.Unique)
	return f, nil
}

// kindType is what sample expects: the Go type for numbers, the grammar type
// for the rest.
func kindType(c column, kind, goType string) string {
	if kind == "int" {
		return goType
	}
	if c.DataType == "date" {
		return "date"
	}
	return kind
}

func lenPtr(c column) *int {
	if c.DataType != "varchar" && c.DataType != "char" || !c.Len.Valid {
		return nil
	}
	n := int(c.Len.Int64)
	return &n
}

func zeroDefault(def string) bool { return def == "" || def == "0" || def == "false" }

// defaultOf returns the default that goes into the gorm tag: only values of
// string, int and bool columns that are plain enough for a struct tag.
func defaultOf(c column, kind string) (def string, ok bool, err error) {
	if !c.Default.Valid || c.Default.String == "NULL" {
		return "", false, nil
	}
	raw := c.Default.String
	switch kind {
	case "time":
		if d := strings.ToLower(raw); timeDefault.MatchString(d) {
			return d, true, nil
		}
		return "", false, nil
	case "text":
		return "", false, nil
	case "string":
		if len(raw) < 2 || raw[0] != '\'' || raw[len(raw)-1] != '\'' {
			return "", false, nil // an expression
		}
		def = strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
	case "bool":
		switch raw {
		case "1", "0":
			def = map[string]string{"1": "true", "0": "false"}[raw]
		default:
			return "", false, fmt.Errorf("default %s is not representable", raw)
		}
	case "int":
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
			return "", false, nil // an expression
		}
		def = raw
	}
	if !safeValue.MatchString(def) {
		return "", false, errors.New("the default value holds characters other than letters, digits and _ . -; change it or drop it")
	}
	return def, true, nil
}

// cleanComment makes a column comment safe for one Go line comment: printable
// characters only, one line.
func cleanComment(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		case unicode.IsPrint(r):
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if len(out) > 200 {
		out = strings.ToValidUTF8(out[:200], "")
	}
	return out
}
