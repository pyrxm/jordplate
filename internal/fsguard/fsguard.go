// Package fsguard confines jordplate's filesystem access to the directory that
// contains the configuration file.
//
// A confined Guard (the default) is backed by an os.Root, so every read and
// write is rejected if it would leave the config directory — whether through
// an absolute path, `..` components, or a symbolic link. The check happens in
// the kernel at open time, so it cannot be raced by swapping a directory for a
// symlink. An unrestricted Guard (--allow-any-path) performs no checks.
package fsguard

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// OutsideError reports a path that resolves outside the config directory.
type OutsideError struct {
	Path string // path as supplied by the caller
	Dir  string // the config directory the path had to stay within
	Err  error  // underlying error from os.Root, if the escape was via a symlink
}

func (e *OutsideError) Error() string {
	return fmt.Sprintf("%s resolves outside the config directory %s (pass --allow-any-path to permit)", e.Path, e.Dir)
}

func (e *OutsideError) Unwrap() error { return e.Err }

// Guard mediates file access for a single render run. Relative paths passed to
// its methods are resolved against Dir().
type Guard struct {
	dir  string
	root *os.Root // nil when unrestricted
}

// Open returns a Guard for dir. When unrestricted is true, paths are not
// confined and the Guard simply forwards to the os package.
func Open(dir string, unrestricted bool) (*Guard, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve config directory: %w", err)
	}
	g := &Guard{dir: abs}
	if unrestricted {
		return g, nil
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("open config directory: %w", err)
	}
	g.root = root
	return g, nil
}

// Close releases the directory handle held by a confined Guard.
func (g *Guard) Close() error {
	if g.root == nil {
		return nil
	}
	return g.root.Close()
}

// Dir returns the absolute config directory.
func (g *Guard) Dir() string { return g.dir }

// Confined reports whether the Guard restricts access to Dir().
func (g *Guard) Confined() bool { return g.root != nil }

// Resolve returns p as a clean absolute path, joining it onto Dir() if it is
// relative. It performs no confinement check.
func (g *Guard) Resolve(p string) string {
	if !filepath.IsAbs(p) {
		p = filepath.Join(g.dir, p)
	}
	return filepath.Clean(p)
}

// Check reports whether p lexically stays inside Dir(). It does not touch the
// filesystem, so symlink escapes are only caught when the path is opened.
// Use it to reject obviously bad paths before doing any work.
func (g *Guard) Check(p string) error {
	_, err := g.rel(p)
	return err
}

// rel maps p to a path relative to Dir() suitable for os.Root methods.
func (g *Guard) rel(p string) (string, error) {
	if g.root == nil {
		return "", nil
	}
	r, err := filepath.Rel(g.dir, g.Resolve(p))
	if err != nil || !filepath.IsLocal(r) {
		return "", &OutsideError{Path: p, Dir: g.dir}
	}
	return r, nil
}

// wrap converts os.Root's symlink-escape error into an OutsideError so users
// get the same actionable message as for lexical escapes. os does not export
// a sentinel for this, so match on the message; if it ever changes the only
// cost is a less helpful error, not a weaker check.
func (g *Guard) wrap(p string, err error) error {
	if err != nil && strings.Contains(err.Error(), "path escapes from parent") {
		return &OutsideError{Path: p, Dir: g.dir, Err: err}
	}
	return err
}

// ReadFile reads the file at p.
func (g *Guard) ReadFile(p string) ([]byte, error) {
	if g.root == nil {
		return os.ReadFile(g.Resolve(p))
	}
	r, err := g.rel(p)
	if err != nil {
		return nil, err
	}
	b, err := g.root.ReadFile(r)
	return b, g.wrap(p, err)
}

// Stat returns file info for p, following symlinks.
func (g *Guard) Stat(p string) (fs.FileInfo, error) {
	if g.root == nil {
		return os.Stat(g.Resolve(p))
	}
	r, err := g.rel(p)
	if err != nil {
		return nil, err
	}
	fi, err := g.root.Stat(r)
	return fi, g.wrap(p, err)
}

// WriteFile writes data to p, creating parent directories (0755) as needed.
func (g *Guard) WriteFile(p string, data []byte, perm fs.FileMode) error {
	if g.root == nil {
		abs := g.Resolve(p)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return err
		}
		return os.WriteFile(abs, data, perm)
	}
	r, err := g.rel(p)
	if err != nil {
		return err
	}
	dir := filepath.Dir(r)
	if err := g.root.MkdirAll(dir, 0o755); err != nil {
		// Go 1.26 reports a symlinked directory that escapes the root as
		// EEXIST rather than an escape error (1.27 reports the escape).
		// Stat follows the symlink and surfaces the real reason.
		if errors.Is(err, fs.ErrExist) {
			if _, serr := g.root.Stat(dir); serr != nil {
				err = serr
			}
		}
		return g.wrap(p, err)
	}
	return g.wrap(p, g.root.WriteFile(r, data, perm))
}

// FS returns a filesystem rooted at directory p. For a confined Guard the
// returned FS cannot reach outside Dir(), even via symlinks.
func (g *Guard) FS(p string) (fs.FS, error) {
	if g.root == nil {
		return os.DirFS(g.Resolve(p)), nil
	}
	r, err := g.rel(p)
	if err != nil {
		return nil, err
	}
	return fs.Sub(g.root.FS(), filepath.ToSlash(r))
}
