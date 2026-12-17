package tenant

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// recorder stands in for the test that calls Lint.
type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func TestLint(t *testing.T) {
	src, err := os.ReadFile("testdata/lint/lint.go")
	must(t, err)
	var want, got []string
	for i, line := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(line, "// want") {
			want = append(want, fmt.Sprintf("lint.go:%d", i+1))
		}
	}
	r := &recorder{TB: t}
	Lint(r, "testdata/lint")
	for _, e := range r.errors {
		file, _, _ := strings.Cut(e, ": ")
		got = append(got, file)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reported\n%s\nwant %v", strings.Join(r.errors, "\n"), want)
	}
}

// The module itself is clean, and Lint finds its packages.
func TestLint_Clean(t *testing.T) { Lint(t, ".") }

func TestLint_NoPackages(t *testing.T) {
	r := &recorder{TB: t}
	Lint(r, t.TempDir())
	if len(r.errors) == 0 {
		t.Error("a directory without Go code passes")
	}
}
