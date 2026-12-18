package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDatabaseDSN(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(s), 0o600))
		return p
	}

	dsn, err := databaseDSN(write("ok.yml", "database:\n  dsn: u:p@tcp(h:1)/db\n"))
	require.NoError(t, err)
	assert.Equal(t, "u:p@tcp(h:1)/db", dsn)

	_, err = databaseDSN(write("empty.yml", "database:\n  debug: true\n"))
	assert.ErrorContains(t, err, "database.dsn is not set")

	_, err = databaseDSN(filepath.Join(dir, "missing.yml"))
	assert.ErrorContains(t, err, "not found")

	// A parse error must not echo the file, which holds the password.
	_, err = databaseDSN(write("bad.yml", "database: [dsn: u:hunter2@tcp(h:1)/db\n  : : :\n"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "hunter2")
}

func TestMakeAPI_PrintsFilesAndNextSteps(t *testing.T) {
	t.Chdir(t.TempDir())
	var out bytes.Buffer
	cmd := root(&out)
	cmd.SetArgs([]string{"make", "api", "Course", "title:string:unique", "--tenant"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "created  internal/course/model.go")
	assert.Contains(t, out.String(), "next: Migrate with the shared handle db, serve from the guarded one: s, err := tenant.Guard(db)")
	assert.Contains(t, out.String(), "next: Run: go test ./internal/course/")
}

func TestTS_WritesTheCalls(t *testing.T) {
	t.Setenv("GOWORK", "off")
	want, err := os.ReadFile("ts/testdata/svc/want.ts")
	require.NoError(t, err)
	t.Chdir("ts/testdata/svc")
	var out bytes.Buffer
	cmd := root(&out)
	cmd.SetArgs([]string{"ts", "."})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, string(want), out.String())
}
