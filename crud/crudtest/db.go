// Package crudtest is the test kit for crud resources.
package crudtest

import (
	"crypto/sha256"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// go test starts a test binary in its package's directory.
var packageDir, _ = os.Getwd()

var base struct {
	sync.Mutex
	db       *gorm.DB
	migrated map[reflect.Type]bool
}

// DB returns a transaction on a MySQL or MariaDB test database with the tables
// of models in it. It is rolled back when the test ends, so tests do not see
// each other's rows. Each package has its own database, created anew by the
// first call in a run.
//
// The server comes from QTOOLKIT_TEST_DSN, whose user must be allowed to create
// databases. Without it the test is skipped, or fails when CI=true.
func DB(t testing.TB, models ...any) *gorm.DB {
	t.Helper()
	db, err := migrate(serverDSN(t), models)
	if err != nil {
		t.Fatalf("crudtest: %v", err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("crudtest: %v", tx.Error)
	}
	t.Cleanup(func() { tx.Rollback() })
	return tx
}

func serverDSN(t testing.TB) string {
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

// migrate works outside the transactions: DDL would commit them.
func migrate(dsn string, models []any) (*gorm.DB, error) {
	base.Lock()
	defer base.Unlock()
	if base.db == nil {
		cfg, err := create(dsn, packageDir)
		if err != nil {
			return nil, err
		}
		db, err := open(cfg)
		if err != nil {
			return nil, err
		}
		base.db, base.migrated = db, map[reflect.Type]bool{}
	}
	for _, m := range models {
		if typ := reflect.TypeOf(m); !base.migrated[typ] {
			if err := base.db.AutoMigrate(m); err != nil {
				return nil, err
			}
			base.migrated[typ] = true
		}
	}
	return base.db, nil
}

// create makes an empty database that is named after owner.
func create(dsn, owner string) (*driver.Config, error) {
	cfg, err := driver.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s_%x", cfg.DBName, sha256.Sum256([]byte(owner)))[:len(cfg.DBName)+13]
	cfg.DBName = ""
	server, err := open(cfg)
	if err != nil {
		return nil, err
	}
	pool, err := server.DB()
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	quoted := "`" + strings.ReplaceAll(name, "`", "``") + "`"
	for _, sql := range []string{"DROP DATABASE IF EXISTS " + quoted, "CREATE DATABASE " + quoted + " CHARACTER SET utf8mb4"} {
		if _, err := pool.Exec(sql); err != nil {
			return nil, err
		}
	}
	cfg.DBName = name
	return cfg, nil
}

func open(cfg *driver.Config) (*gorm.DB, error) {
	return gorm.Open(mysql.Open(cfg.FormatDSN()), &gorm.Config{Logger: logger.Discard})
}
