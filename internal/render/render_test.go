package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pyrxm/jordplate/internal/fsguard"
	"github.com/zclconf/go-cty/cty"
)

func guard(t *testing.T, dir string, unrestricted bool) *fsguard.Guard {
	t.Helper()
	g, err := fsguard.Open(dir, unrestricted)
	if err != nil {
		t.Fatalf("fsguard.Open: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func writeTpl(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write template: %v", err)
	}
	return path
}

func TestRender_HappyPath(t *testing.T) {
	dir := t.TempDir()
	tpl := writeTpl(t, dir, "deployment.j2", `name={{ name }} replicas={{ replicas }}`)

	values := cty.ObjectVal(map[string]cty.Value{
		"name":     cty.StringVal("svc"),
		"replicas": cty.NumberIntVal(3),
	})
	got, err := Render(guard(t, dir, false), tpl, values)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got != "name=svc replicas=3" {
		t.Errorf("got %q", got)
	}
}

func TestRender_StrictUndefinedRaises(t *testing.T) {
	dir := t.TempDir()
	// `mising` typo (vs `missing`); strict mode should reject this.
	tpl := writeTpl(t, dir, "t.j2", `value={{ mising }}`)

	values := cty.ObjectVal(map[string]cty.Value{
		"missing": cty.StringVal("ok"),
	})
	_, err := Render(guard(t, dir, false), tpl, values)
	if err == nil {
		t.Fatal("expected error for undefined variable, got nil")
	}
	if !strings.Contains(err.Error(), "mising") {
		t.Errorf("error %q should name the missing variable", err)
	}
}

func TestRender_NilValuesProducesEmptyContext(t *testing.T) {
	dir := t.TempDir()
	tpl := writeTpl(t, dir, "t.j2", `static text`)

	got, err := Render(guard(t, dir, false), tpl, cty.NilVal)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got != "static text" {
		t.Errorf("got %q", got)
	}
}

func TestRender_LoopsAndDicts(t *testing.T) {
	dir := t.TempDir()
	tpl := writeTpl(t, dir, "t.j2", `{% for k, v in tags.items() | sort %}{{ k }}={{ v }};{% endfor %}`)

	values := cty.ObjectVal(map[string]cty.Value{
		"tags": cty.ObjectVal(map[string]cty.Value{
			"app": cty.StringVal("svc"),
			"env": cty.StringVal("prod"),
		}),
	})
	got, err := Render(guard(t, dir, false), tpl, values)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got != "app=svc;env=prod;" {
		t.Errorf("got %q", got)
	}
}

func TestRender_NonExistentTemplate(t *testing.T) {
	dir := t.TempDir()
	_, err := Render(guard(t, dir, false), filepath.Join(dir, "missing.j2"), cty.EmptyObjectVal)
	if err == nil {
		t.Fatal("expected error for missing template, got nil")
	}
}

// includeFixture lays out:
//
//	<tmp>/root/templates/            (source templates; the config dir is root)
//	<tmp>/root/partials/header.j2    "HEADER"
//	<tmp>/root/partials/wrapper.j2   includes "header.j2" (sibling-relative)
//	<tmp>/outside/secret.j2          "SECRET"
//
// and returns (root, path to secret.j2).
func includeFixture(t *testing.T) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "root")
	outside := filepath.Join(tmp, "outside")
	for _, d := range []string{filepath.Join(root, "templates"), filepath.Join(root, "partials"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTpl(t, filepath.Join(root, "partials"), "header.j2", "HEADER")
	writeTpl(t, filepath.Join(root, "partials"), "wrapper.j2", `[{% include "header.j2" %}]`)
	secret := writeTpl(t, outside, "secret.j2", "SECRET")
	return root, secret
}

func TestRender_IncludeInsideConfigDir(t *testing.T) {
	root, _ := includeFixture(t)
	tpl := writeTpl(t, filepath.Join(root, "templates"), "main.j2",
		`{% include "../partials/header.j2" %} {% include "../partials/wrapper.j2" %}`)

	got, err := Render(guard(t, root, false), tpl, cty.EmptyObjectVal)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got != "HEADER [HEADER]" {
		t.Errorf("got %q, want %q", got, "HEADER [HEADER]")
	}
}

func TestRender_IncludeCycleIsAnError(t *testing.T) {
	// Without a depth limit this overflows the stack and kills the process.
	root := t.TempDir()
	writeTpl(t, root, "b.j2", `{% include "a.j2" %}`)
	tpl := writeTpl(t, root, "a.j2", `{% include "b.j2" %}`)

	_, err := Render(guard(t, root, false), tpl, cty.EmptyObjectVal)
	if err == nil || !strings.Contains(err.Error(), "nested more than") {
		t.Fatalf("err = %v, want include depth error", err)
	}
}

func TestRender_IncludeOutsideConfigDirRejected(t *testing.T) {
	root, secret := includeFixture(t)
	if err := os.Symlink(secret, filepath.Join(root, "partials", "link.j2")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	cases := map[string]string{
		"relative":       `{% include "../../outside/secret.j2" %}`,
		"absolute":       `{% include "` + filepath.ToSlash(secret) + `" %}`,
		"symlink":        `{% include "../partials/link.j2" %}`,
		"extends":        `{% extends "../../outside/secret.j2" %}`,
		"import":         `{% import "../../outside/secret.j2" as s %}`,
		"from_import":    `{% from "../../outside/secret.j2" import x %}`,
		"ignore_missing": `{% include "../../outside/secret.j2" ignore missing %}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			tpl := writeTpl(t, filepath.Join(root, "templates"), name+".j2", body)
			got, err := Render(guard(t, root, false), tpl, cty.EmptyObjectVal)
			if strings.Contains(got, "SECRET") {
				t.Fatalf("template outside config dir was rendered: %q", got)
			}
			// `ignore missing` swallows the resolve error by design; the
			// important part is that nothing was read.
			if name != "ignore_missing" && (err == nil || !strings.Contains(err.Error(), "outside the config directory")) {
				t.Errorf("Render = %q, %v; want confinement error", got, err)
			}
		})
	}
}

func TestRender_SourceOutsideConfigDirRejected(t *testing.T) {
	root, secret := includeFixture(t)
	_, err := Render(guard(t, root, false), secret, cty.EmptyObjectVal)
	if err == nil || !strings.Contains(err.Error(), "--allow-any-path") {
		t.Errorf("err = %v, want confinement error", err)
	}
}

func TestRender_IncludeOutsideAllowedWhenUnrestricted(t *testing.T) {
	root, _ := includeFixture(t)
	tpl := writeTpl(t, filepath.Join(root, "templates"), "main.j2", `{% include "../../outside/secret.j2" %}`)

	got, err := Render(guard(t, root, true), tpl, cty.EmptyObjectVal)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got != "SECRET" {
		t.Errorf("got %q, want SECRET", got)
	}
}
