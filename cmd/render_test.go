package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pyrxm/jordplate/internal/config"
)

func TestRunHooks_NoOpWhenEmpty(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := runHooks(&stdout, &stderr, "pre_hook", nil, t.TempDir(), true, false); err != nil {
		t.Fatalf("runHooks(empty): %v", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("empty hooks produced output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestRunHooks_ExecutesInOrder(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	hooks := []config.Hook{
		{Name: "first", Command: []string{"sh", "-c", "echo a >> " + marker}},
		{Name: "second", Command: []string{"sh", "-c", "echo b >> " + marker}},
	}
	var stdout, stderr bytes.Buffer
	if err := runHooks(&stdout, &stderr, "pre_hook", hooks, dir, true, false); err != nil {
		t.Fatalf("runHooks: %v", err)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if string(got) != "a\nb\n" {
		t.Errorf("marker = %q, want %q", string(got), "a\nb\n")
	}
	if !strings.Contains(stdout.String(), "running pre_hook 'first'") {
		t.Errorf("stdout missing first announcement: %q", stdout.String())
	}
}

func TestRunHooks_DryRunDoesNotExecute(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	hooks := []config.Hook{
		{Name: "h", Command: []string{"sh", "-c", "echo a >> " + marker}},
	}
	var stdout, stderr bytes.Buffer
	if err := runHooks(&stdout, &stderr, "pre_hook", hooks, dir, true, true); err != nil {
		t.Fatalf("runHooks: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("dry-run created marker file: stat err = %v", err)
	}
	if !strings.Contains(stdout.String(), "would run pre_hook 'h'") {
		t.Errorf("stdout missing dry-run notice: %q", stdout.String())
	}
}

func TestRunHooks_DoesNotEchoCommand(t *testing.T) {
	// Commands can carry secrets (tokens from env() or file()), and stdout
	// usually ends up in CI logs.
	hooks := []config.Hook{{Name: "h", Command: []string{"sh", "-c", "true", "secret-token"}}}
	var stdout, stderr bytes.Buffer
	if err := runHooks(&stdout, &stderr, "pre_hook", hooks, t.TempDir(), true, false); err != nil {
		t.Fatalf("runHooks: %v", err)
	}
	if strings.Contains(stdout.String(), "secret-token") {
		t.Errorf("hook command echoed to stdout: %q", stdout.String())
	}
}

func TestRunHooks_SkipsWhenAllowExecFalse(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	hooks := []config.Hook{
		{Name: "h", Command: []string{"sh", "-c", "echo a >> " + marker}},
	}
	var stdout, stderr bytes.Buffer
	if err := runHooks(&stdout, &stderr, "pre_hook", hooks, dir, false, false); err != nil {
		t.Fatalf("runHooks: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("--allow-exec=false ran the hook: stat err = %v", err)
	}
	if !strings.Contains(stderr.String(), "skipping 1 pre_hook(s)") {
		t.Errorf("stderr missing skip notice: %q", stderr.String())
	}
}

func TestRunHooks_PropagatesNonZeroExit(t *testing.T) {
	hooks := []config.Hook{
		{Name: "boom", Command: []string{"sh", "-c", "exit 7"}},
	}
	var stdout, stderr bytes.Buffer
	err := runHooks(&stdout, &stderr, "post_hook", hooks, t.TempDir(), true, false)
	if err == nil {
		t.Fatal("expected error from non-zero exit, got nil")
	}
	if !strings.Contains(err.Error(), "post_hook 'boom' failed") {
		t.Errorf("error = %v, want post_hook 'boom' failed", err)
	}
}

// renderFixture creates <tmp>/proj (config dir, with hello.j2) and
// <tmp>/outside, writes cfg to proj/jordplate.hcl, and returns (proj, outside).
func renderFixture(t *testing.T, cfg string) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	proj := filepath.Join(tmp, "proj")
	outside := filepath.Join(tmp, "outside")
	for _, d := range []string{proj, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(proj, "hello.j2"), []byte("hello {{ who }}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg = strings.ReplaceAll(cfg, "OUTSIDE", filepath.ToSlash(outside))
	if err := os.WriteFile(filepath.Join(proj, "jordplate.hcl"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return proj, outside
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("unexpected entry in %s: %s", dir, e.Name())
	}
}

func TestRunRender_RenderErrorWritesNothing(t *testing.T) {
	// "b" has no value for {{ who }}, so it fails after "a" rendered fine.
	proj, _ := renderFixture(t, `
template "a" {
  source      = "hello.j2"
  destination = "out/a.txt"
  values      = { who = "world" }
}
template "b" {
  source      = "hello.j2"
  destination = "out/b.txt"
}
`)
	var stdout, stderr bytes.Buffer
	err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl")})
	if err == nil || !strings.Contains(err.Error(), "render template 'b'") {
		t.Fatalf("err = %v, want render error for template 'b'", err)
	}
	if _, err := os.Stat(filepath.Join(proj, "out")); !os.IsNotExist(err) {
		t.Errorf("output written before template 'b' failed (stat err = %v)", err)
	}
}

func TestRunRender_DuplicateDestinationRejected(t *testing.T) {
	proj, _ := renderFixture(t, `
template "a" {
  source      = "hello.j2"
  destination = "out/same.txt"
  values      = { who = "a" }
}
template "b" {
  source      = "hello.j2"
  destination = "./out/same.txt"
  values      = { who = "b" }
}
`)
	var stdout, stderr bytes.Buffer
	err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl")})
	if err == nil || !strings.Contains(err.Error(), "'a' and 'b'") {
		t.Fatalf("err = %v, want duplicate destination error naming 'a' and 'b'", err)
	}
	if _, err := os.Stat(filepath.Join(proj, "out")); !os.IsNotExist(err) {
		t.Errorf("output written despite duplicate destination (stat err = %v)", err)
	}
}

func TestRunRender_WritesInsideConfigDir(t *testing.T) {
	proj, _ := renderFixture(t, `
template "a" {
  source      = "hello.j2"
  destination = "out/a.txt"
  values      = { who = "world" }
}
`)
	var stdout, stderr bytes.Buffer
	if err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl")}); err != nil {
		t.Fatalf("runRender: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(proj, "out", "a.txt"))
	if err != nil || string(got) != "hello world" {
		t.Errorf("out/a.txt = %q, %v", got, err)
	}
}

func TestRunRender_RejectsPathsOutsideConfigDir(t *testing.T) {
	cases := map[string]string{
		"dest_dotdot":   `source = "hello.j2"` + "\n" + `destination = "../outside/x.txt"`,
		"dest_absolute": `source = "hello.j2"` + "\n" + `destination = "OUTSIDE/x.txt"`,
		"source_abs":    `source = "OUTSIDE/evil.j2"` + "\n" + `destination = "out/x.txt"`,
		"source_dotdot": `source = "../outside/evil.j2"` + "\n" + `destination = "out/x.txt"`,
	}
	for name, attrs := range cases {
		t.Run(name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "hook-ran")
			// A valid template first: it must not be written either, and the
			// pre_hook must not run, because path validation happens up front.
			proj, outside := renderFixture(t, `
pre_hook "marker" {
  command = ["sh", "-c", "touch `+filepath.ToSlash(marker)+`"]
}
template "good" {
  source      = "hello.j2"
  destination = "out/good.txt"
  values      = { who = "x" }
}
template "bad" {
  `+attrs+`
  values = { who = "x" }
}
`)
			if err := os.WriteFile(filepath.Join(outside, "evil.j2"), []byte("evil"), 0o644); err != nil {
				t.Fatal(err)
			}

			for _, dry := range []bool{false, true} {
				var stdout, stderr bytes.Buffer
				err := runRender(&stdout, &stderr, renderOptions{
					configPath: filepath.Join(proj, "jordplate.hcl"),
					allowExec:  true,
					dryRun:     dry,
				})
				if err == nil || !strings.Contains(err.Error(), "--allow-any-path") {
					t.Fatalf("dryRun=%v: err = %v, want confinement error", dry, err)
				}
			}
			if _, err := os.Stat(filepath.Join(proj, "out")); !os.IsNotExist(err) {
				t.Errorf("out/ was created before validation failed: %v", err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("pre_hook ran before validation failed: %v", err)
			}
			if _, err := os.Stat(filepath.Join(outside, "x.txt")); !os.IsNotExist(err) {
				t.Errorf("file written outside config dir: %v", err)
			}
		})
	}
}

func TestRunRender_RejectsSymlinkEscape(t *testing.T) {
	for _, tc := range []struct{ name, link, target, dest string }{
		{"dir", "out", "../outside", "out/x.txt"},
		{"dangling_file", "x.txt", "../outside/x.txt", "x.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proj, outside := renderFixture(t, `
template "a" {
  source      = "hello.j2"
  destination = "`+tc.dest+`"
  values      = { who = "x" }
}
`)
			if err := os.Symlink(tc.target, filepath.Join(proj, tc.link)); err != nil {
				t.Skipf("symlinks unsupported: %v", err)
			}
			var stdout, stderr bytes.Buffer
			err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl")})
			if err == nil || !strings.Contains(err.Error(), "--allow-any-path") {
				t.Fatalf("err = %v, want confinement error", err)
			}
			assertEmptyDir(t, outside)
		})
	}
}

func TestRunRender_AllowAnyPath(t *testing.T) {
	proj, outside := renderFixture(t, `
template "a" {
  source      = "hello.j2"
  destination = "../outside/x.txt"
  values      = { who = "anywhere" }
}
`)
	var stdout, stderr bytes.Buffer
	err := runRender(&stdout, &stderr, renderOptions{
		configPath:   filepath.Join(proj, "jordplate.hcl"),
		allowAnyPath: true,
	})
	if err != nil {
		t.Fatalf("runRender: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(outside, "x.txt"))
	if err != nil || string(got) != "hello anywhere" {
		t.Errorf("outside/x.txt = %q, %v", got, err)
	}
}

func TestRunRender_URLGetNeedsAllowNet(t *testing.T) {
	proj, _ := renderFixture(t, `
locals {
  body = url_get("http://127.0.0.1:1/")
}
`)
	var stdout, stderr bytes.Buffer
	err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl")})
	if err == nil || !strings.Contains(err.Error(), "--allow-net") {
		t.Errorf("err = %v, want --allow-net hint", err)
	}
}
