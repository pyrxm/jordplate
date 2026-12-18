package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/armor"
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

// ageEncrypt returns plaintext encrypted to r, in age's ASCII armor.
func ageEncrypt(t *testing.T, plaintext string, r age.Recipient) string {
	t.Helper()
	var buf bytes.Buffer
	aw := armor.NewWriter(&buf)
	w, err := age.Encrypt(aw, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(plaintext)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

const secretsCfg = `
locals {
  secrets = { for k, v in yamldecode(file("secrets.yaml")) : k => decrypt(v) }
}
template "a" {
  source      = "hello.j2"
  destination = "out/a.txt"
  values      = { who = local.secrets.db }
}
`

// secretsFixture writes cfg plus proj/secrets.yaml holding ct as a YAML block
// scalar under "db", and changes into proj (file() resolves against the
// working directory). It returns (proj, outside).
func secretsFixture(t *testing.T, cfg, ct string) (string, string) {
	t.Helper()
	proj, outside := renderFixture(t, cfg)
	yaml := "db: |\n  " + strings.ReplaceAll(strings.TrimSuffix(ct, "\n"), "\n", "\n  ") + "\n"
	if err := os.WriteFile(filepath.Join(proj, "secrets.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(proj)
	return proj, outside
}

func newAgeKey(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRunRender_DecryptsYAMLSecretsWithIdentityFile(t *testing.T) {
	unrelated, right := newAgeKey(t), newAgeKey(t)
	proj, outside := secretsFixture(t, secretsCfg, ageEncrypt(t, "s3cr3t", right.Recipient()))
	// age-keygen layout, with an older key first as during a key rotation.
	keyFile := filepath.Join(outside, "key.txt")
	keys := "# created: 2026-12-18T00:00:00Z\n# public key: " + unrelated.Recipient().String() + "\n" + unrelated.String() +
		"\n# public key: " + right.Recipient().String() + "\n" + right.String() + "\n"
	if err := os.WriteFile(keyFile, []byte(keys), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl"), ageIdentityFiles: []string{keyFile}})
	if err != nil {
		t.Fatalf("runRender: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(proj, "out", "a.txt"))
	if err != nil || string(got) != "hello s3cr3t" {
		t.Errorf("out/a.txt = %q, %v", got, err)
	}
}

func TestRunRender_DryRunShowsPlaceholderWithoutKey(t *testing.T) {
	cfg := secretsCfg + `
pre_hook "h" {
  command = ["echo", local.secrets.db]
}
`
	proj, _ := secretsFixture(t, cfg, ageEncrypt(t, "s3cr3t", newAgeKey(t).Recipient()))
	var stdout, stderr bytes.Buffer
	if err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl"), dryRun: true}); err != nil {
		t.Fatalf("runRender: %v", err)
	}
	out := stdout.String()
	for _, want := range []string{"hello ENCRYPTED", "would run pre_hook 'h'\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "s3cr3t") {
		t.Errorf("stdout leaks plaintext:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(proj, "out")); !os.IsNotExist(err) {
		t.Errorf("dry-run wrote output (stat err = %v)", err)
	}
}

func TestRunRender_DecryptWithoutKeyFails(t *testing.T) {
	proj, _ := secretsFixture(t, secretsCfg, ageEncrypt(t, "s3cr3t", newAgeKey(t).Recipient()))
	var stdout, stderr bytes.Buffer
	err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl")})
	if err == nil || !strings.Contains(err.Error(), "--age-identity") {
		t.Fatalf("err = %v, want --age-identity hint", err)
	}
	if _, err := os.Stat(filepath.Join(proj, "out")); !os.IsNotExist(err) {
		t.Errorf("output written without a key (stat err = %v)", err)
	}
}

func TestRunRender_PassphraseFileTrailingNewline(t *testing.T) {
	r, err := age.NewScryptRecipient("pw")
	if err != nil {
		t.Fatal(err)
	}
	r.SetWorkFactor(10)
	proj, outside := secretsFixture(t, secretsCfg, ageEncrypt(t, "s3cr3t", r))
	passFile := filepath.Join(outside, "pass")
	if err := os.WriteFile(passFile, []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl"), agePassphraseFile: passFile}); err != nil {
		t.Fatalf("runRender: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(proj, "out", "a.txt"))
	if err != nil || string(got) != "hello s3cr3t" {
		t.Errorf("out/a.txt = %q, %v", got, err)
	}
}

func TestRunRender_DryRunIgnoresKeyFlags(t *testing.T) {
	proj, outside := secretsFixture(t, secretsCfg, ageEncrypt(t, "s3cr3t", newAgeKey(t).Recipient()))
	var stdout, stderr bytes.Buffer
	err := runRender(&stdout, &stderr, renderOptions{
		configPath:       filepath.Join(proj, "jordplate.hcl"),
		dryRun:           true,
		ageIdentityFiles: []string{filepath.Join(outside, "missing")},
	})
	if err != nil {
		t.Fatalf("runRender: %v", err)
	}
}

func TestRenderCmd_RepeatedAgeIdentityUsesAll(t *testing.T) {
	// Key Vault CSI mounts each secret as its own file, so a rotation passes
	// the old and new key as two flags; both must be used.
	old, cur := newAgeKey(t), newAgeKey(t)
	proj, outside := secretsFixture(t, secretsCfg, ageEncrypt(t, "s3cr3t", old.Recipient()))
	oldFile, curFile := filepath.Join(outside, "old.txt"), filepath.Join(outside, "new.txt")
	for f, id := range map[string]*age.X25519Identity{oldFile: old, curFile: cur} {
		if err := os.WriteFile(f, []byte(id.String()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	t.Cleanup(func() {
		_ = renderCmd.Flags().Lookup("age-identity").Value.(interface{ Replace([]string) error }).Replace(nil)
	})
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	rootCmd.SetArgs([]string{"render", "-c", filepath.Join(proj, "jordplate.hcl"), "--age-identity", oldFile, "--age-identity", curFile})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("render: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(proj, "out", "a.txt"))
	if err != nil || string(got) != "hello s3cr3t" {
		t.Errorf("out/a.txt = %q, %v", got, err)
	}
}

func TestRunRender_ErrorsDoNotQuotePlaintext(t *testing.T) {
	// main prints the returned error; mistakes that involve a secret must not
	// copy it into CI or pod logs.
	const plain = "s3cr3t-pl41n"
	id := newAgeKey(t)
	cases := map[string]struct{ cfg, tpl string }{
		"count":           {cfg: `count = local.secrets.db`},
		"for_each":        {cfg: `for_each = local.secrets.db`},
		"enabled":         {cfg: `enabled = local.secrets.db`},
		"arithmetic":      {cfg: `values = { who = local.secrets.db + 1 }`},
		"template attr":   {tpl: `{{ who.missing }}`},
		"template call":   {tpl: `{{ who(1) }}`},
		"template index":  {tpl: `{{ who[100] }}`},
		"template filter": {tpl: `{{ who | int + undefined_thing }}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			extra := c.cfg
			if extra == "" {
				extra = `values = { who = local.secrets.db }`
			}
			cfg := "locals {\n  secrets = { for k, v in yamldecode(file(\"secrets.yaml\")) : k => decrypt(v) }\n}\n" +
				"template \"a\" {\n  source      = \"hello.j2\"\n  destination = \"out/a.txt\"\n  " + extra + "\n}\n"
			proj, outside := secretsFixture(t, cfg, ageEncrypt(t, plain, id.Recipient()))
			if c.tpl != "" {
				if err := os.WriteFile(filepath.Join(proj, "hello.j2"), []byte(c.tpl), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			keyFile := filepath.Join(outside, "key.txt")
			if err := os.WriteFile(keyFile, []byte(id.String()+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl"), ageIdentityFiles: []string{keyFile}})
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), plain) {
				t.Errorf("error quotes the plaintext: %v", err)
			}
		})
	}
}

func TestRunHooks_DryRunDoesNotEchoCommand(t *testing.T) {
	// Dry-run previews often run in CI; like a real run, print only the name.
	hooks := []config.Hook{{Name: "login", Command: []string{"docker", "login", "-p", "secret-token"}}}
	var stdout, stderr bytes.Buffer
	if err := runHooks(&stdout, &stderr, "pre_hook", hooks, t.TempDir(), true, true); err != nil {
		t.Fatalf("runHooks: %v", err)
	}
	if got := stdout.String(); got != "would run pre_hook 'login'\n" {
		t.Errorf("stdout = %q, want only the hook name", got)
	}
}

func TestRunRender_DuplicateDestinationDifferentCase(t *testing.T) {
	// On case-insensitive filesystems (macOS, Windows) these name one file,
	// so the second template would silently overwrite the first.
	old := foldCaseDest
	foldCaseDest = true
	t.Cleanup(func() { foldCaseDest = old })
	proj, _ := renderFixture(t, `
template "a" {
  source      = "hello.j2"
  destination = "out/App.txt"
  values      = { who = "a" }
}
template "b" {
  source      = "hello.j2"
  destination = "out/app.txt"
  values      = { who = "b" }
}
`)
	var stdout, stderr bytes.Buffer
	err := runRender(&stdout, &stderr, renderOptions{configPath: filepath.Join(proj, "jordplate.hcl")})
	if err == nil || !strings.Contains(err.Error(), "'a' and 'b'") {
		t.Fatalf("err = %v, want duplicate destination error naming 'a' and 'b'", err)
	}
}
