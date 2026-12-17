package gen

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
)

// Make writes the files of a resource below root and reports each one. A file
// that already exists is left as it is. Nothing is written outside root, and
// nothing at all when a path is not allowed.
func Make(root string, o Options) ([]File, error) {
	m, err := build(o)
	if err != nil {
		return nil, err
	}
	dir := o.Dir
	if dir == "" {
		dir = "internal"
	}
	if !filepath.IsLocal(dir) {
		return nil, fmt.Errorf("dir %q must be a relative path inside the repository", dir)
	}
	dir = filepath.ToSlash(filepath.Clean(dir))
	files, err := render(dir, m)
	if err != nil {
		return nil, err
	}
	for i := range files {
		files[i].Tenant = m.Tenant
	}

	// os.Root refuses paths that leave root, symlinks included.
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()

	var missing []int
	for i, f := range files {
		switch _, err := r.Lstat(f.Path); {
		case err == nil:
			files[i].Status, files[i].Content = "exists", ""
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, i)
		default:
			return nil, fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	if o.DryRun {
		for _, i := range missing {
			files[i].Status = "dry-run"
		}
		return files, nil
	}
	if len(missing) == 0 {
		return files, nil
	}
	if err := r.MkdirAll(path.Dir(files[0].Path), 0o755); err != nil {
		return nil, err
	}
	for _, i := range missing {
		f, err := r.OpenFile(files[i].Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) { // created since the check
			files[i].Status, files[i].Content = "exists", ""
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", files[i].Path, err)
		}
		_, err = f.WriteString(files[i].Content)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", files[i].Path, err)
		}
		files[i].Status = "created"
	}
	return files, nil
}
