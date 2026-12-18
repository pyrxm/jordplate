package render

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"

	"github.com/nikolalohinski/gonja/v2"
	"github.com/nikolalohinski/gonja/v2/exec"
	"github.com/nikolalohinski/gonja/v2/loaders"
	"github.com/pyrxm/jordplate/internal/config"
	"github.com/pyrxm/jordplate/internal/fsguard"
	"github.com/zclconf/go-cty/cty"
)

// Render loads a Jinja2 template from sourcePath and renders it with values
// (a cty value, typically the `values` attribute of a template block). A
// relative sourcePath is resolved against fsys.Dir().
//
// The template and anything it pulls in via {% include %}, {% import %},
// {% from %} or {% extends %} are read through fsys, so a confined Guard keeps
// them inside the config directory.
//
// Undefined variables raise a render-time error rather than silently producing
// empty output, so typos in templates surface immediately.
func Render(fsys *fsguard.Guard, sourcePath string, values cty.Value) (string, error) {
	source := fsys.Resolve(sourcePath)
	loader := &guardedLoader{fs: fsys, dir: filepath.Dir(source)}

	cfg := gonja.DefaultConfig.Inherit()
	cfg.StrictUndefined = true

	tpl, err := exec.NewTemplate(source, cfg, loader, gonja.DefaultEnvironment)
	if err != nil {
		return "", fmt.Errorf("parse template: %w", err)
	}

	// config.Load only lets objects through, and null means no variables.
	ctx, ok := config.ToGo(values).(map[string]any)
	if !ok {
		ctx = map[string]any{}
	}

	out, err := tpl.ExecuteToString(exec.NewContext(ctx))
	if err != nil {
		return "", fmt.Errorf("execute template: %w", err)
	}
	return out, nil
}

// guardedLoader is a gonja loader that reads through an fsguard.Guard. It
// replaces gonja's FileSystemLoader, which accepts any absolute path or `..`.
// As with FileSystemLoader, relative names resolve against dir: the directory
// of the template doing the including.
type guardedLoader struct {
	fs    *fsguard.Guard
	dir   string
	depth int // include/import/extends nesting, so a cycle errors instead of overflowing the stack
}

const maxIncludeDepth = 100

func (l *guardedLoader) Resolve(name string) (string, error) {
	p := name
	if !filepath.IsAbs(p) {
		p = filepath.Join(l.dir, p)
	}
	p = filepath.Clean(p)
	if err := l.fs.Check(p); err != nil {
		return "", err
	}
	return p, nil
}

func (l *guardedLoader) Read(name string) (io.Reader, error) {
	p, err := l.Resolve(name)
	if err != nil {
		return nil, err
	}
	b, err := l.fs.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(b), nil
}

func (l *guardedLoader) Inherit(from string) (loaders.Loader, error) {
	if l.depth >= maxIncludeDepth {
		return nil, fmt.Errorf("templates nested more than %d deep at %s; do they include each other?", maxIncludeDepth, from)
	}
	if from == "" {
		return &guardedLoader{fs: l.fs, dir: l.dir, depth: l.depth + 1}, nil
	}
	p, err := l.Resolve(from)
	if err != nil {
		return nil, err
	}
	return &guardedLoader{fs: l.fs, dir: filepath.Dir(p), depth: l.depth + 1}, nil
}
