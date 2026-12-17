package db

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/spf13/viper"
	"gorm.io/gorm"
)

type logPerson struct {
	ID    uint64
	Email string `gorm:"size:255;uniqueIndex"`
	Age   int
}

const logAddress = "ann@log.example"

// TestLogHoldsNoValues reads what a program prints when statements with an address in
// them fail: neither the statement nor the error of the database may show it. It runs this test again as another process, because gorm's default logger keeps the
// stdout the process started with.
func TestLogHoldsNoValues(t *testing.T) {
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	if debug := os.Getenv("DB_LOG_CHILD"); debug != "" {
		storeTwice(t, dsn, debug == "debug")
		return
	}
	for _, mode := range []string{"normal", "debug"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestLogHoldsNoValues$")
			cmd.Env = append(os.Environ(), "DB_LOG_CHILD="+mode)
			raw, err := cmd.CombinedOutput()
			out := string(raw)
			if err != nil {
				t.Fatalf("the program failed: %v\n%s", err, out)
			}
			for _, want := range []string{"INSERT INTO", "SET `age`=?", "Error 1366", "no_such_column", "Scan error on column index 0", "log_test.go"} {
				if !strings.Contains(out, want) {
					t.Errorf("%q is not in the log:\n%s", want, out)
				}
			}
			// A lookup that finds nothing is an answer, not a failure. Debug shows its
			// statement, like any other.
			if strings.Contains(out, "record not found") {
				t.Errorf("a lookup that found nothing is logged as an error:\n%s", out)
			}
			if got := strings.Contains(out, "age = ? AND email = ?"); got != (mode == "debug") {
				t.Errorf("the statement of that lookup is in the log: %v\n%s", got, out)
			}
			if strings.Contains(out, logAddress) {
				t.Errorf("the address is in the log:\n%s", out)
			}
		})
	}
}

func storeTwice(t *testing.T, dsn string, debug bool) {
	viper.Set("database.dsn", dsn)
	viper.Set("database.debug", debug)
	g := MustGet()
	if err := g.AutoMigrate(&logPerson{}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Migrator().DropTable(&logPerson{}) }()
	if err := g.Create(&logPerson{Email: logAddress}).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&logPerson{Email: logAddress}).Error; !errors.Is(err, gorm.ErrDuplicatedKey) {
		t.Error("the second Create did not return gorm.ErrDuplicatedKey")
	}

	if err := g.Where("age = ? AND email = ?", 99, logAddress).Take(&logPerson{}).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Error("Take without a row did not return gorm.ErrRecordNotFound")
	}

	// Scan logs through a recorder of its own
	var n int
	if err := g.Raw("SELECT no_such_column FROM log_people WHERE email = ?", logAddress).Scan(&n).Error; err == nil {
		t.Error("no error for an unknown column")
	}
	if err := g.Raw("SELECT COUNT(*) FROM log_people WHERE email = ?", logAddress).Scan(&n).Error; err != nil || n != 1 {
		t.Error(n, err)
	}
	// database/sql names the value it cannot convert
	if err := g.Raw("SELECT email FROM log_people").Scan(&n).Error; err == nil || !strings.Contains(err.Error(), logAddress) {
		t.Error("want a Scan error with the value")
	}

	// the database names the value in the error; the caller still gets all of it
	err := g.Model(&logPerson{}).Where("id > 0").Update("age", "o'neill "+logAddress).Error
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != 1366 || !strings.Contains(me.Message, logAddress) {
		t.Errorf("want error 1366 with the value")
	}
}
