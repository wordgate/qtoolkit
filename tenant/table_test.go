package tenant

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

// named is a second model of the courses without a TenantID, whose table is
// written in some other way. The guard must not take it for a table without one.
type named struct {
	ID    int64
	Title string
}

type (
	spaced  named
	leading named
	aliased named
	upper   named
	parens  named
	comment named
	absent  named
	inSelf  named
	quoted2 named
	control named
	literal named
)

func (spaced) TableName() string  { return "courses " }
func (leading) TableName() string { return " courses" }
func (aliased) TableName() string { return "courses c" }
func (upper) TableName() string   { return "COURSES" }
func (parens) TableName() string  { return "(courses)" }
func (comment) TableName() string { return "courses/**/" }
func (absent) TableName() string  { return "not_there" }
func (inSelf) TableName() string  { return testSchema + ".courses" }
func (quoted2) TableName() string { return testSchema + ".`courses`" }
func (control) TableName() string { return "courses\x00" }
func (literal) TableName() string { return "`courses`" }

var testSchema string // gorm asks for the name when the model is used first

func TestGuard_TableNames(t *testing.T) {
	w := newWorld(t, "pool")
	must(t, w.g.Raw("SELECT DATABASE()").Scan(&testSchema).Error)
	var cases []attempt
	add := func(name string, model any, list func(db *gorm.DB) (any, error)) {
		cases = append(cases,
			attempt{name + "/find", list},
			attempt{name + "/update", write(func(db *gorm.DB) *gorm.DB { return db.Model(model).Where("id = ?", 3).Update("title", "stolen") })},
			attempt{name + "/delete", write(func(db *gorm.DB) *gorm.DB { return db.Where("id = ?", 3).Delete(model) })},
		)
	}
	add("space behind", &spaced{}, listOf[spaced])
	add("space before", &leading{}, listOf[leading])
	add("alias", &aliased{}, listOf[aliased])
	add("upper case", &upper{}, listOf[upper])
	add("parentheses", &parens{}, listOf[parens])
	add("comment", &comment{}, listOf[comment])
	add("no such table", &absent{}, listOf[absent])
	add("schema", &inSelf{}, listOf[inSelf])
	add("schema, quoted", &quoted2{}, listOf[quoted2])
	add("control character", &control{}, listOf[control])

	// There is a table with the backticks in its name, but gorm reads courses.
	const create = "CREATE TABLE ```courses``` (id BIGINT PRIMARY KEY, title VARCHAR(10))"
	const drop = "DROP TABLE IF EXISTS ```courses```"
	w.exec(t, drop)
	w.exec(t, create)
	t.Cleanup(func() { w.exec(t, drop) })
	add("name of another table", &literal{}, listOf[literal])
	for _, table := range []string{"courses", "`courses`", "courses c", "courses AS plains", "COURSES", testSchema + ".courses", "plains, courses", "plains JOIN courses"} {
		cases = append(cases, attempt{"Table(" + table + ")", func(db *gorm.DB) (any, error) {
			var out []map[string]any
			err := db.Model(&Plain{}).Table(table).Find(&out).Error
			return out, err
		}})
	}
	w.refused(t, cases)
}

func listOf[T any](db *gorm.DB) (any, error) {
	var out []T
	err := db.Find(&out).Error
	return out, err
}

type later struct {
	ID   int64
	Name string
}

type elsewhere struct {
	ID   int64
	Name string
}

func (elsewhere) TableName() string { return testSchema + ".plains" }

func TestGuard_TableIsLookedUpAgain(t *testing.T) {
	w := newWorld(t, "pool")
	must(t, w.g.Migrator().DropTable(&later{}))
	if err := w.A.Find(&[]later{}).Error; !errors.Is(err, ErrUnsafe) {
		t.Errorf("no table: %v, want ErrUnsafe", err)
	}
	must(t, w.g.AutoMigrate(&later{}))
	must(t, w.A.Find(&[]later{}).Error)

	must(t, w.g.Raw("SELECT DATABASE()").Scan(&testSchema).Error)
	var got []elsewhere
	if err := w.A.Where("id = ? AND plains.id = ?", 1, 1).Find(&got).Error; err != nil || len(got) != 1 {
		t.Errorf("table with a schema: %+v, %v", got, err)
	}
}
