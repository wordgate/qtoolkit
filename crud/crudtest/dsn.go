package crudtest

import (
	"sync"
	"testing"
)

var service struct {
	sync.Mutex
	dsn string
}

// DSN returns the address of a database for a service that opens its own connections:
// without the transaction of DB, so that requests can race for a row. It is the same one
// for all tests of a package, created anew by the first call in a run, and not the one
// that DB and Run use, so they may test the same tables. Nothing is rolled back: rows
// stay until the next run, so each test makes its own. It skips and fails as DB does.
func DSN(t testing.TB) string {
	t.Helper()
	server := serverDSN(t)
	service.Lock()
	defer service.Unlock()
	if service.dsn == "" {
		cfg, err := create(server, packageDir+" DSN")
		if err != nil {
			t.Fatalf("crudtest: %v", err)
		}
		service.dsn = cfg.FormatDSN()
	}
	return service.dsn
}
