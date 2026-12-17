package gen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var courseOpts = Options{
	Name:    "Course",
	Fields:  []string{"title:string:required,max=200,unique", "credits:int:min=0", "level:string:oneof=a|b,default=a,filter"},
	Actions: []string{"publish"},
}

func statuses(fs []File) map[string]string {
	m := map[string]string{}
	for _, f := range fs {
		m[filepath.Base(f.Path)] = f.Status
	}
	return m
}

func TestMake_CreatesThenKeeps(t *testing.T) {
	root := t.TempDir()
	files, err := Make(root, courseOpts)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"model.go": "created", "resource.go": "created", "hooks.go": "created",
		"actions.go": "created", "factory.go": "created", "api_test.go": "created",
	}, statuses(files))

	hooks := filepath.Join(root, "internal/course/hooks.go")
	require.NoError(t, os.WriteFile(hooks, []byte("package course // mine\n"), 0o644))
	before := snapshot(t, root)

	again, err := Make(root, courseOpts)
	require.NoError(t, err)
	for _, f := range again {
		assert.Equal(t, "exists", f.Status, f.Path)
		assert.Empty(t, f.Content)
	}
	assert.Equal(t, before, snapshot(t, root), "second run changes nothing")
}

func TestMake_MissingFileIsCreatedOthersKept(t *testing.T) {
	root := t.TempDir()
	_, err := Make(root, courseOpts)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(root, "internal/course/factory.go")))
	files, err := Make(root, courseOpts)
	require.NoError(t, err)
	assert.Equal(t, "created", statuses(files)["factory.go"])
	assert.Equal(t, "exists", statuses(files)["model.go"])
}

func TestMake_DryRunWritesNothing(t *testing.T) {
	root := t.TempDir()
	o := courseOpts
	o.DryRun = true
	files, err := Make(root, o)
	require.NoError(t, err)
	for _, f := range files {
		assert.Equal(t, "dry-run", f.Status)
		assert.NotEmpty(t, f.Content)
	}
	assert.Empty(t, snapshot(t, root))
}

func TestMake_StaysInsideRoot(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
	// A symlink inside the generated directory too.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "internal"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "internal", "course")))

	for name, dir := range map[string]string{
		"dotdot":        "../x",
		"deep dotdot":   "a/../../x",
		"absolute":      outside,
		"symlink dir":   "link",
		"symlink below": "link/sub",
		"symlink pkg":   "internal",
	} {
		t.Run(name, func(t *testing.T) {
			o := courseOpts
			o.Dir = dir
			_, err := Make(root, o)
			require.Error(t, err)
			assert.Empty(t, snapshot(t, outside), "nothing written outside")
		})
	}
}

func TestMake_FileThatIsASymlinkIsNotFollowed(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "target.go")
	dir := filepath.Join(root, "internal/course")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "model.go")))

	files, err := Make(root, courseOpts)
	// Either an error or "exists": never a write through the link.
	if err == nil {
		assert.Equal(t, "exists", statuses(files)["model.go"])
	}
	assert.NoFileExists(t, outside)
}

func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			m[p] = string(b)
		}
		return nil
	})
	return m
}

func TestMake_FactoryWithoutImportsHasNoEmptyImportBlock(t *testing.T) {
	files, err := Make(t.TempDir(), Options{Name: "Course", Fields: []string{"title:string"}, DryRun: true})
	require.NoError(t, err)
	for _, f := range files {
		assert.NotContains(t, f.Content, "import ()", f.Path)
	}
}
