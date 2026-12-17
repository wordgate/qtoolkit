package tenant

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Lint fails the test for each use of gorm's Raw or Exec in the packages under
// dir, outside of test files, unless the function around it calls [Bypass]. Raw
// SQL on the shared handle is the one thing that the guard does not see. The
// packages must compile.
func Lint(t testing.TB, dir string) {
	t.Helper()
	cmd := exec.Command("go", "list", "-export", "-deps", "-json=ImportPath,Export,DepOnly,Dir,GoFiles,CgoFiles", "./...")
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Errorf("tenant.Lint: go list in %s: %v\n%s", dir, err, &stderr)
		return
	}

	type listed struct {
		ImportPath, Export, Dir string
		DepOnly                 bool
		GoFiles, CgoFiles       []string
	}
	var packages []listed
	exports := map[string]string{}
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var p listed
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Errorf("tenant.Lint: go list: %v", err)
			return
		}
		exports[p.ImportPath] = p.Export
		if !p.DepOnly {
			packages = append(packages, p)
		}
	}
	if len(packages) == 0 {
		t.Errorf("tenant.Lint: no packages in %s", dir)
	}

	fset := token.NewFileSet()
	imports := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) { return os.Open(exports[path]) })
	for _, p := range packages {
		var files []*ast.File
		for _, name := range append(p.GoFiles, p.CgoFiles...) {
			f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				t.Errorf("tenant.Lint: %v", err)
				return
			}
			files = append(files, f)
		}
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
		if _, err := (&types.Config{Importer: imports, FakeImportC: true}).Check(p.ImportPath, fset, files, info); err != nil {
			t.Errorf("tenant.Lint: %v", err)
			return
		}
		for _, f := range files {
			for _, decl := range f.Decls {
				lint(t, fset, info, decl)
			}
		}
	}
}

func lint(t testing.TB, fset *token.FileSet, info *types.Info, decl ast.Decl) {
	t.Helper()
	var raw []*ast.Ident
	bypass := false
	ast.Inspect(decl, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if f, ok := info.Uses[id].(*types.Func); ok && f.Pkg() != nil && f.Signature().Params().Len() > 0 { // not Callback().Raw()
				switch f.Pkg().Path() + "." + f.Name() {
				case "gorm.io/gorm.Raw", "gorm.io/gorm.Exec":
					raw = append(raw, id)
				case "github.com/wordgate/qtoolkit/tenant.Bypass":
					bypass = true
				}
			}
		}
		return true
	})
	if bypass {
		return
	}
	for _, id := range raw {
		at := fset.Position(id.Pos())
		t.Errorf("%s:%d: gorm's %s is not scoped to a tenant; in a migration or a report over all tenants call tenant.Bypass",
			filepath.Base(at.Filename), at.Line, id.Name)
	}
}
