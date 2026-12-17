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

// index is one index of the table, without the primary key. Bad is why it
// cannot be written into a tag, or "": the model then leaves it out.
type index struct {
	Name   string
	Unique bool
	Cols   []string
	Bad    string
}

type tableInfo struct {
	Columns []column
	Indexes []index
}

// standard are the columns whose reserved Go names are the generator's own.
var standard = []string{"id", "created_at", "updated_at", "deleted_at", "tenant_id"}

var secretName = regexp.MustCompile(`(?i)password|passwd|passcode|passphrase|secret|token|hash|salt|private|credential|recovery|backup_?code|api_?keys?|(^|_)(pwd|pins?|otp|totp|mfa|seeds?|cvv|ssn|keys?)($|_)|_keys?$`)

// tagSafe is text that survives a struct tag: no quote, backslash, backtick,
// semicolon or control character.
var tagSafe = regexp.MustCompile("^[^\"\\\\`;\\p{C}]*$")

var (
	identRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	tableRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	enumRe     = regexp.MustCompile(`^enum\(('[^']*')(,'[^']*')*\)$`)
	enumItemRe = regexp.MustCompile(`'([^']*)'`)
)

// readTable reads the columns and indexes of table from the database at dsn. Errors never
// carry the DSN, the user, the password or the address.
func readTable(dsn, table string) (info *tableInfo, err error) {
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
	info = &tableInfo{}
	for rows.Next() {
		var c column
		var nullable string
		if err := rows.Scan(&c.Name, &c.DataType, &c.ColumnType, &nullable, &c.Default, &c.Key, &c.Extra, &c.Len, &c.Comment); err != nil {
			return nil, safeError(table, err)
		}
		c.Nullable = nullable == "YES"
		info.Columns = append(info.Columns, c)
	}
	if err := rows.Err(); err != nil {
		return nil, safeError(table, err)
	}
	if len(info.Columns) == 0 {
		return nil, fmt.Errorf("table %s: not found in the database of database.dsn", table)
	}

	stats, err := db.QueryContext(ctx, `SELECT index_name, non_unique, column_name, sub_part, index_type, collation
		FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ?
		ORDER BY index_name, seq_in_index`, table)
	if err != nil {
		return nil, safeError(table, err)
	}
	defer stats.Close()
	byName := map[string]*index{}
	for stats.Next() {
		var name, kind string
		var nonUnique int
		var col, collation sql.NullString
		var sub sql.NullInt64
		if err := stats.Scan(&name, &nonUnique, &col, &sub, &kind, &collation); err != nil {
			return nil, safeError(table, err)
		}
		if name == "PRIMARY" {
			continue
		}
		ix := byName[name]
		if ix == nil {
			info.Indexes = append(info.Indexes, index{Name: name, Unique: nonUnique == 0})
			ix = &info.Indexes[len(info.Indexes)-1]
			byName[name] = ix
			if !identRe.MatchString(name) {
				ix.Bad = "the index name is not letters, digits and _"
			}
		}
		switch {
		case !col.Valid:
			ix.Bad = "the index is on an expression"
		case sub.Valid:
			ix.Bad = "the index covers a column prefix"
		case kind != "BTREE":
			ix.Bad = "the index is not a plain B-tree index"
		case collation.String == "D":
			ix.Bad = "the index is descending"
		}
		ix.Cols = append(ix.Cols, col.String)
	}
	if err := stats.Err(); err != nil {
		return nil, safeError(table, err)
	}
	return info, nil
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
//
// A client may write only the columns named in writable, and a primary key that
// the database does not make. The table cannot say which columns are for clients.
func fromColumns(m *model, table string, info *tableInfo, writable []string) error {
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
	for _, w := range writable {
		if !slices.ContainsFunc(info.Columns, func(c column) bool { return c.Name == w }) {
			return fmt.Errorf("writable %s.%s: no such column", table, w)
		}
	}
	for _, c := range info.Columns {
		where := table + "." + c.Name
		if !identRe.MatchString(c.Name) {
			return fmt.Errorf("column %s: want letters, digits and _, starting with a letter", where)
		}
		f, err := fromColumn(c, info.Indexes, func(why string) { m.Warnings = append(m.Warnings, where+": "+why) })
		if err != nil {
			return fmt.Errorf("column %s: %w", where, err)
		}
		switch named := slices.Contains(writable, c.Name); {
		case named && f.Crud == "":
			return fmt.Errorf("writable %s: the column cannot be writable (a key, a time of the row, the tenant, or a secret by its name)", where)
		case !named && f.Crud == "write":
			f.Crud, f.Binding = "", nil
			if !c.Nullable && !c.Default.Valid {
				f.Comment = strings.TrimSpace(f.Comment + " (not writable and without a default: set it in beforeSave)")
			}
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

	// A tenant_id column makes a tenant resource, with or without the flag.
	i := slices.IndexFunc(m.Fields, func(f Field) bool { return f.Column == "tenant_id" })
	switch {
	case i < 0 && m.Tenant:
		return fmt.Errorf("table %s: --tenant needs a tenant_id column", table)
	case i < 0:
		missingIndexes(m, table, info)
		return nil
	}
	m.Tenant, m.TenantType = true, m.Fields[i].GoType
	// A key the client chooses is unique across tenants too.
	for _, f := range m.Fields {
		if f.Crud == "create" && slices.Contains(f.Gorm, "primaryKey") {
			m.TenantWarnings = append(m.TenantWarnings, fmt.Sprintf("%s.%s (PRIMARY, chosen by the client)", table, f.Column))
		}
	}
	for _, ix := range info.Indexes {
		if ix.Unique && !slices.Contains(ix.Cols, "tenant_id") {
			name := ix.Name
			if !identRe.MatchString(name) {
				name = "unusual name"
			}
			m.TenantWarnings = append(m.TenantWarnings, fmt.Sprintf("%s.%s (%s)", table, strings.Join(ix.Cols, "+"), name))
		}
	}
	missingIndexes(m, table, info)
	return nil
}

// missingIndexes lists the indexes the list needs and the table lacks: it
// sorts by created_at, within the tenant when there is one. The table is not
// changed.
func missingIndexes(m *model, table string, info *tableInfo) {
	if !m.HasCreatedAt {
		return
	}
	want := []string{"created_at"}
	if m.Tenant {
		want = []string{"tenant_id", "created_at"}
	}
	if slices.ContainsFunc(info.Indexes, func(ix index) bool { return len(ix.Cols) >= len(want) && slices.Equal(ix.Cols[:len(want)], want) }) {
		return
	}
	m.MissingIndexes = append(m.MissingIndexes, fmt.Sprintf("CREATE INDEX idx_%s_created_at ON %s (%s)", table, table, strings.Join(want, ", ")))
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

func fromColumn(c column, indexes []index, warn func(string)) (*Field, error) {
	f := &Field{Name: pascal(c.Name), Column: c.Name, JSON: words(c.Name), Comment: cleanComment(c.Comment)}
	if c.Name == "tenant_id" && (c.Key == "PRI" || c.Nullable) {
		return nil, errors.New("tenant_id must be NOT NULL and not the primary key")
	}
	secret := secretName.MatchString(c.Name) || secretName.MatchString(snake(c.Name))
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

	if c.Name == "tenant_id" {
		if kind != "int" && kind != "string" {
			return nil, errors.New("tenant_id must be an integer or a string")
		}
		// Not writable and not readable: the guard sets it.
		f.GoType, f.Hidden = goType, true
		f.Gorm = append(f.Gorm, typeTag, "not null")
		f.dbTags(c, indexes, warn)
		return f, nil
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
		if d, ok, why := defaultOf(c, kind); ok {
			f.Gorm = append(f.Gorm, "default:"+d)
		} else if why != "" {
			warn(why)
		}
		if c.Name == "deleted_at" {
			f.GoType, f.Hidden = "gorm.DeletedAt", true
		}
		f.dbTags(c, indexes, warn)
		return f, nil
	}

	def, hasDef, why := defaultOf(c, kind)
	if why != "" {
		warn(why)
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
			f.dbTags(c, indexes, warn)
			return f, nil
		}
		f.Gorm = append(f.Gorm, "autoIncrement:false")
		f.dbTags(c, indexes, warn)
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
	if hasDef {
		f.Gorm = append(f.Gorm, "default:"+defaultTag(def))
	}
	f.dbTags(c, indexes, warn)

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

// defaultOf returns the default that goes into the gorm tag. why says, when
// the column has a default that cannot be written there.
func defaultOf(c column, kind string) (def string, ok bool, why string) {
	if !c.Default.Valid || c.Default.String == "NULL" {
		return "", false, ""
	}
	raw := c.Default.String
	const cannot = "the default value cannot be written into a tag"
	switch kind {
	case "time":
		if d := strings.ToLower(raw); timeDefault.MatchString(d) {
			return d, true, ""
		}
		return "", false, cannot
	case "string", "text":
		if len(raw) < 2 || raw[0] != '\'' || raw[len(raw)-1] != '\'' {
			return "", false, cannot // an expression
		}
		def = strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
	case "bool":
		if raw != "1" && raw != "0" {
			return "", false, cannot
		}
		def = map[string]string{"1": "true", "0": "false"}[raw]
	case "int":
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
			return "", false, cannot
		}
		def = raw
	}
	if !safeValue.MatchString(def) {
		return "", false, cannot
	}
	return def, true, ""
}

// defaultTag writes the empty string default as GORM reads it.
func defaultTag(def string) string {
	if def == "" {
		return "''"
	}
	return def
}

// dbTags adds what AutoMigrate compares with the existing table besides the
// type: the comment and the indexes under their own names. A comment that
// cannot be written is reported, because AutoMigrate would change the column.
func (f *Field) dbTags(c column, indexes []index, warn func(string)) {
	if c.Comment != "" {
		if tagSafe.MatchString(c.Comment) {
			f.Gorm = append(f.Gorm, "comment:"+c.Comment)
		} else {
			warn("the column comment cannot be written into a tag")
		}
	}
	for _, ix := range indexes {
		pos := slices.Index(ix.Cols, c.Name)
		// An index the model does not mention is left alone by AutoMigrate.
		if pos < 0 || ix.Bad != "" {
			continue
		}
		kind := "index"
		if ix.Unique {
			kind, f.Unique = "uniqueIndex", true
		}
		tag := kind + ":" + ix.Name
		if len(ix.Cols) > 1 {
			tag += ",priority:" + strconv.Itoa(pos+1)
		}
		f.Gorm = append(f.Gorm, tag)
	}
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
