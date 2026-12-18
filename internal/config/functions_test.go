package config

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pyrxm/jordplate/internal/fsguard"
	"github.com/zclconf/go-cty/cty"
)

// confined returns a Guard that confines file access to dir.
func confined(t *testing.T, dir string) *fsguard.Guard {
	t.Helper()
	g, err := fsguard.Open(dir, false)
	if err != nil {
		t.Fatalf("fsguard.Open: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

// outsideFixture creates <tmp>/root and <tmp>/outside/secret.txt and returns
// (root, path to secret).
func outsideFixture(t *testing.T) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "root")
	outside := filepath.Join(tmp, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("s3cr3t"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, secret
}

func wantOutsideErr(t *testing.T, err error) {
	t.Helper()
	var oe *fsguard.OutsideError
	if !errors.As(err, &oe) {
		t.Fatalf("err = %v, want *fsguard.OutsideError", err)
	}
}

func TestEnvFunc(t *testing.T) {
	t.Setenv("JORDPLATE_TEST", "value")

	cases := []struct {
		name string
		args []cty.Value
		env  map[string]string
		want string
	}{
		{"set", []cty.Value{cty.StringVal("JORDPLATE_TEST")}, nil, "value"},
		{"unset_no_default", []cty.Value{cty.StringVal("JORDPLATE_MISSING")}, nil, ""},
		{"unset_with_default", []cty.Value{cty.StringVal("JORDPLATE_MISSING"), cty.StringVal("fallback")}, nil, "fallback"},
		{"set_default_ignored", []cty.Value{cty.StringVal("JORDPLATE_TEST"), cty.StringVal("fallback")}, nil, "value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := envFunc.Call(tc.args)
			if err != nil {
				t.Fatalf("envFunc.Call: %v", err)
			}
			if got.AsString() != tc.want {
				t.Errorf("env%v = %q, want %q", tc.args, got.AsString(), tc.want)
			}
		})
	}
}

func TestFileFunc(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	fn := fileFunc(confined(t, dir))
	got, err := fn.Call([]cty.Value{cty.StringVal(path)})
	if err != nil {
		t.Fatalf("fileFunc: %v", err)
	}
	if got.AsString() != "hello" {
		t.Errorf("file = %q, want hello", got.AsString())
	}

	if _, err := fn.Call([]cty.Value{cty.StringVal(filepath.Join(dir, "missing"))}); err == nil {
		t.Error("expected error for missing file, got nil")
	}
}

func TestFileFuncs_RejectOutsideConfigDir(t *testing.T) {
	root, secret := outsideFixture(t)
	g := confined(t, root)
	rel, err := filepath.Rel(root, secret)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	for _, p := range []string{secret, filepath.Join(root, rel), link} {
		t.Run(filepath.Base(p), func(t *testing.T) {
			_, err := fileFunc(g).Call([]cty.Value{cty.StringVal(p)})
			if err == nil || !strings.Contains(err.Error(), "--allow-any-path") {
				t.Errorf("file(%q): err = %v, want confinement error", p, err)
			}
			_, err = tryFileFunc(g).Call([]cty.Value{cty.StringVal(p), cty.StringVal("fallback")})
			if err == nil {
				t.Errorf("tryfile(%q) fell back instead of failing", p)
			}
			_, err = fileexistsFunc(g).Call([]cty.Value{cty.StringVal(p)})
			if err == nil {
				t.Errorf("fileexists(%q) succeeded, want error", p)
			}
		})
	}

	_, err = filesetFunc(g).Call([]cty.Value{cty.StringVal(filepath.Dir(secret)), cty.StringVal("*")})
	wantOutsideErr(t, err)
}

func TestFileFuncs_AllowAnyPath(t *testing.T) {
	root, secret := outsideFixture(t)
	g, err := fsguard.Open(root, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fileFunc(g).Call([]cty.Value{cty.StringVal(secret)})
	if err != nil || got.AsString() != "s3cr3t" {
		t.Errorf("file = %v, %v; want s3cr3t", got, err)
	}
}

// Running from outside the config directory makes relative paths escape it;
// the error should say why rather than only suggesting --allow-any-path.
func TestFileFunc_RelativeFromOtherWorkingDirExplains(t *testing.T) {
	root, _ := outsideFixture(t)
	t.Chdir(filepath.Dir(root))
	_, err := fileFunc(confined(t, root)).Call([]cty.Value{cty.StringVal("data.txt")})
	if err == nil || !strings.Contains(err.Error(), "working directory") {
		t.Errorf("err = %v, want working-directory hint", err)
	}
	wantOutsideErr(t, err)
}

// Relative paths resolve against the working directory, so running from the
// config directory (the common case) keeps working unchanged.
func TestFileFunc_RelativeToWorkingDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data.txt"), []byte("rel"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	got, err := fileFunc(confined(t, dir)).Call([]cty.Value{cty.StringVal("data.txt")})
	if err != nil || got.AsString() != "rel" {
		t.Errorf("file(data.txt) = %v, %v; want rel", got, err)
	}
}

func TestTryFileFunc(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(path, []byte("present"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	tryFile := tryFileFunc(confined(t, dir))
	got, err := tryFile.Call([]cty.Value{cty.StringVal(path), cty.StringVal("fallback")})
	if err != nil {
		t.Fatalf("tryfile (existing): %v", err)
	}
	if got.AsString() != "present" {
		t.Errorf("got %q, want present", got.AsString())
	}

	got, err = tryFile.Call([]cty.Value{cty.StringVal(filepath.Join(dir, "missing")), cty.StringVal("fallback")})
	if err != nil {
		t.Fatalf("tryfile (missing): %v", err)
	}
	if got.AsString() != "fallback" {
		t.Errorf("got %q, want fallback", got.AsString())
	}
}

func TestExecFunc_Disabled(t *testing.T) {
	fn := execFunc(false, "")
	_, err := fn.Call([]cty.Value{cty.StringVal("echo"), cty.StringVal("hi")})
	if err == nil {
		t.Fatal("expected error when exec is disabled, got nil")
	}
}

func TestExecFunc_Allowed(t *testing.T) {
	fn := execFunc(true, "")
	got, err := fn.Call([]cty.Value{cty.StringVal("echo"), cty.StringVal("hello"), cty.StringVal("world")})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if got.AsString() != "hello world" {
		t.Errorf("got %q, want 'hello world'", got.AsString())
	}
}

func TestCoalesceFunc(t *testing.T) {
	cases := []struct {
		name    string
		args    []cty.Value
		want    cty.Value
		wantErr bool
	}{
		{"skip_empty_strings", []cty.Value{cty.StringVal(""), cty.StringVal(""), cty.StringVal("found"), cty.StringVal("later")}, cty.StringVal("found"), false},
		{"skip_null", []cty.Value{cty.NullVal(cty.String), cty.StringVal("first")}, cty.StringVal("first"), false},
		{"mixed_types", []cty.Value{cty.StringVal(""), cty.NumberIntVal(42)}, cty.NumberIntVal(42), false},
		{"all_empty", []cty.Value{cty.StringVal(""), cty.StringVal("")}, cty.NilVal, true},
		{"all_null", []cty.Value{cty.NullVal(cty.String), cty.NullVal(cty.String)}, cty.NilVal, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := coalesceFunc.Call(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Errorf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("coalesce: %v", err)
			}
			if !got.RawEquals(tc.want) {
				t.Errorf("got %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestStartsEndsWith(t *testing.T) {
	cases := []struct {
		fn        string
		s, p      string
		want      bool
	}{
		{"startswith", "hello-world", "hello", true},
		{"startswith", "hello-world", "world", false},
		{"endswith", "hello-world", "world", true},
		{"endswith", "hello-world", "hello", false},
	}
	for _, tc := range cases {
		t.Run(tc.fn+"_"+tc.s+"_"+tc.p, func(t *testing.T) {
			fn := startsWithFunc
			if tc.fn == "endswith" {
				fn = endsWithFunc
			}
			got, err := fn.Call([]cty.Value{cty.StringVal(tc.s), cty.StringVal(tc.p)})
			if err != nil {
				t.Fatalf("%s: %v", tc.fn, err)
			}
			if got.True() != tc.want {
				t.Errorf("%s(%q,%q) = %v, want %v", tc.fn, tc.s, tc.p, got.True(), tc.want)
			}
		})
	}
}

func TestFilesetFunc(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"a.yaml", "b.yaml", "c.txt", "sub/d.yaml", "sub/nested/e.yaml"} {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	cases := []struct {
		name    string
		pattern string
		want    []string
	}{
		{"shallow", "*.yaml", []string{"a.yaml", "b.yaml"}},
		{"recursive", "**/*.yaml", []string{"a.yaml", "b.yaml", "sub/d.yaml", "sub/nested/e.yaml"}},
		{"no_matches", "*.json", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := filesetFunc(confined(t, dir)).Call([]cty.Value{cty.StringVal(dir), cty.StringVal(tc.pattern)})
			if err != nil {
				t.Fatalf("fileset: %v", err)
			}
			converted := ToGo(got)
			var paths []string
			if converted != nil {
				for _, v := range converted.([]any) {
					paths = append(paths, v.(string))
				}
			}
			sort.Strings(paths)
			if !reflect.DeepEqual(paths, tc.want) {
				t.Errorf("pattern %q: got %v, want %v", tc.pattern, paths, tc.want)
			}
		})
	}
}

func TestFilesetFunc_DoesNotFollowSymlinkedDirs(t *testing.T) {
	// current -> . used to list every file again under current/,
	// current/current/, ... (and links multiply that).
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(dir, "current")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink("a.yaml", filepath.Join(dir, "link.yaml")); err != nil {
		t.Fatal(err)
	}

	for _, pattern := range []string{"**/*.yaml", "**"} {
		got, err := filesetFunc(confined(t, dir)).Call([]cty.Value{cty.StringVal(dir), cty.StringVal(pattern)})
		if err != nil {
			t.Fatalf("fileset: %v", err)
		}
		var paths []string
		for _, v := range ToGo(got).([]any) {
			paths = append(paths, v.(string))
		}
		sort.Strings(paths)
		// Symlinked files are still listed; symlinked directories are not.
		if want := []string{"a.yaml", "link.yaml"}; !reflect.DeepEqual(paths, want) {
			t.Errorf("pattern %q: got %v, want %v", pattern, paths, want)
		}
	}
}

func TestMergeFunc(t *testing.T) {
	dir := t.TempDir()
	hcl := `
locals {
  base    = { app = "svc", env = "dev" }
  extra   = { region = "us-east", env = "prod" }
  merged  = merge(local.base, local.extra)
}
template "t" {
  source      = "x.j2"
  destination = "x.out"
  values = { merged = local.merged }
}
`
	cfg, err := Load(writeHCL(t, dir, hcl), Options{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := ToGo(cfg.Locals["merged"]).(map[string]any)
	want := map[string]any{
		"app":    "svc",
		"env":    "prod", // later arg wins
		"region": "us-east",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged = %v, want %v", got, want)
	}
}

func TestContainsFunc(t *testing.T) {
	dir := t.TempDir()
	hcl := `
locals {
  envs        = ["dev", "staging", "prod"]
  has_prod    = contains(local.envs, "prod")
  has_qa      = contains(local.envs, "qa")
}
template "t" {
  source      = "x.j2"
  destination = "x.out"
  values = {
    has_prod = local.has_prod
    has_qa   = local.has_qa
  }
}
`
	cfg, err := Load(writeHCL(t, dir, hcl), Options{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Locals["has_prod"].True() {
		t.Error("contains(envs, prod) should be true")
	}
	if cfg.Locals["has_qa"].True() {
		t.Error("contains(envs, qa) should be false")
	}
}

func TestFilesetFunc_InvalidPattern(t *testing.T) {
	_, err := filesetFunc(confined(t, t.TempDir())).Call([]cty.Value{cty.StringVal("."), cty.StringVal("[invalid")})
	if err == nil {
		t.Error("expected error for invalid pattern, got nil")
	}
}

func TestAlltrueAnytrue(t *testing.T) {
	cases := []struct {
		name           string
		list           cty.Value
		wantAll, wantAny bool
	}{
		{"empty", cty.ListValEmpty(cty.Bool), true, false},
		{"all_true_bool", cty.ListVal([]cty.Value{cty.True, cty.True}), true, true},
		{"all_true_strings", cty.ListVal([]cty.Value{cty.StringVal("true"), cty.StringVal("true")}), true, true},
		{"mixed", cty.TupleVal([]cty.Value{cty.True, cty.StringVal("true"), cty.False}), false, true},
		{"all_false", cty.ListVal([]cty.Value{cty.False, cty.False}), false, false},
		{"non_true_strings", cty.ListVal([]cty.Value{cty.StringVal("yes"), cty.StringVal("no")}), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := alltrueFunc.Call([]cty.Value{tc.list})
			if err != nil {
				t.Fatalf("alltrue: %v", err)
			}
			if got.True() != tc.wantAll {
				t.Errorf("alltrue = %v, want %v", got.True(), tc.wantAll)
			}
			got, err = anytrueFunc.Call([]cty.Value{tc.list})
			if err != nil {
				t.Fatalf("anytrue: %v", err)
			}
			if got.True() != tc.wantAny {
				t.Errorf("anytrue = %v, want %v", got.True(), tc.wantAny)
			}
		})
	}
}

func TestTransposeFunc(t *testing.T) {
	in := cty.MapVal(map[string]cty.Value{
		"a": cty.ListVal([]cty.Value{cty.StringVal("1"), cty.StringVal("2")}),
		"b": cty.ListVal([]cty.Value{cty.StringVal("2"), cty.StringVal("3")}),
	})
	got, err := transposeFunc.Call([]cty.Value{in})
	if err != nil {
		t.Fatalf("transpose: %v", err)
	}
	want := map[string]any{
		"1": []any{"a"},
		"2": []any{"a", "b"},
		"3": []any{"b"},
	}
	if !reflect.DeepEqual(ToGo(got), want) {
		t.Errorf("got %v, want %v", ToGo(got), want)
	}
}

func TestTransposeFunc_NullsAreErrors(t *testing.T) {
	// A null used to panic inside transpose, and users saw a goroutine dump.
	for name, in := range map[string]cty.Value{
		"null_element": cty.MapVal(map[string]cty.Value{
			"a": cty.ListVal([]cty.Value{cty.StringVal("x"), cty.NullVal(cty.String)}),
		}),
		"null_list": cty.MapVal(map[string]cty.Value{"a": cty.NullVal(cty.List(cty.String))}),
		"null_map":  cty.NullVal(cty.Map(cty.List(cty.String))),
	} {
		_, err := transposeFunc.Call([]cty.Value{in})
		if err == nil || strings.Contains(err.Error(), "panic") {
			t.Errorf("%s: err = %v, want a plain error", name, err)
		}
	}
}

func TestCollectionFuncs_NullArgumentIsError(t *testing.T) {
	null := cty.NullVal(cty.List(cty.String))
	if _, err := alltrueFunc.Call([]cty.Value{null}); err == nil {
		t.Error("alltrue(null): want error")
	}
	if _, err := anytrueFunc.Call([]cty.Value{null}); err == nil {
		t.Error("anytrue(null): want error")
	}
	if _, err := indexFunc.Call([]cty.Value{null, cty.StringVal("x")}); err == nil {
		t.Error("index(null, x): want error")
	}
}

func TestIndexFunc_OnlyListsAndTuples(t *testing.T) {
	x, y := cty.StringVal("x"), cty.StringVal("y")
	for name, list := range map[string]cty.Value{
		"list":  cty.ListVal([]cty.Value{y, x}),
		"tuple": cty.TupleVal([]cty.Value{y, x}),
	} {
		got, err := indexFunc.Call([]cty.Value{list, x})
		if err != nil || !got.RawEquals(cty.NumberIntVal(1)) {
			t.Errorf("index(%s, x) = %#v, %v; want 1", name, got, err)
		}
	}
	// Maps and sets have no positions; index used to return their sorted-key order.
	for name, coll := range map[string]cty.Value{
		"object": cty.ObjectVal(map[string]cty.Value{"b": y, "a": x}),
		"map":    cty.MapVal(map[string]cty.Value{"b": y, "a": x}),
		"set":    cty.SetVal([]cty.Value{y, x}),
	} {
		if got, err := indexFunc.Call([]cty.Value{coll, x}); err == nil {
			t.Errorf("index(%s, x) = %#v, want error", name, got)
		}
	}
}

func TestPathFunctions(t *testing.T) {
	if got, err := basenameFunc.Call([]cty.Value{cty.StringVal("/a/b/c.txt")}); err != nil || got.AsString() != "c.txt" {
		t.Errorf("basename = %v, %v; want c.txt", got.AsString(), err)
	}
	if got, err := dirnameFunc.Call([]cty.Value{cty.StringVal("/a/b/c.txt")}); err != nil || got.AsString() != "/a/b" {
		t.Errorf("dirname = %v, %v; want /a/b", got.AsString(), err)
	}
	if got, err := abspathFunc.Call([]cty.Value{cty.StringVal(".")}); err != nil || !filepath.IsAbs(got.AsString()) {
		t.Errorf("abspath did not return absolute path: %v, %v", got.AsString(), err)
	}
}

func TestPathexpandFunc(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir available")
	}
	cases := []struct {
		in, want string
	}{
		{"~", home},
		{"~/foo", filepath.Join(home, "foo")},
		{"/literal/path", "/literal/path"},
		{"relative/path", "relative/path"},
	}
	for _, tc := range cases {
		got, err := pathexpandFunc.Call([]cty.Value{cty.StringVal(tc.in)})
		if err != nil {
			t.Fatalf("pathexpand(%q): %v", tc.in, err)
		}
		if got.AsString() != tc.want {
			t.Errorf("pathexpand(%q) = %q, want %q", tc.in, got.AsString(), tc.want)
		}
	}
}

func TestFileexistsFunc(t *testing.T) {
	dir := t.TempDir()
	fpath := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(fpath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	fileexists := fileexistsFunc(confined(t, dir))
	got, err := fileexists.Call([]cty.Value{cty.StringVal(fpath)})
	if err != nil || !got.True() {
		t.Errorf("existing file: got=%v err=%v", got, err)
	}

	got, err = fileexists.Call([]cty.Value{cty.StringVal(filepath.Join(dir, "missing"))})
	if err != nil || got.True() {
		t.Errorf("missing file: got=%v err=%v", got, err)
	}

	if _, err := fileexists.Call([]cty.Value{cty.StringVal(dir)}); err == nil {
		t.Error("fileexists on a directory should error")
	}
}

func TestBase64Funcs(t *testing.T) {
	enc, err := base64EncodeFunc.Call([]cty.Value{cty.StringVal("hello world")})
	if err != nil {
		t.Fatal(err)
	}
	if enc.AsString() != "aGVsbG8gd29ybGQ=" {
		t.Errorf("base64encode = %q", enc.AsString())
	}
	dec, err := base64DecodeFunc.Call([]cty.Value{enc})
	if err != nil {
		t.Fatal(err)
	}
	if dec.AsString() != "hello world" {
		t.Errorf("round-trip mismatch: %q", dec.AsString())
	}
	if _, err := base64DecodeFunc.Call([]cty.Value{cty.StringVal("not base64!!!")}); err == nil {
		t.Error("base64decode should error on invalid input")
	}
}

func TestUrlencodeFunc(t *testing.T) {
	got, err := urlencodeFunc.Call([]cty.Value{cty.StringVal("hello world & friends")})
	if err != nil {
		t.Fatal(err)
	}
	if got.AsString() != "hello+world+%26+friends" {
		t.Errorf("urlencode = %q", got.AsString())
	}
}

func TestHashFunctions(t *testing.T) {
	cases := []struct {
		name string
		fn   func(cty.Value) (cty.Value, error)
		want string
	}{
		{"md5", func(v cty.Value) (cty.Value, error) { return md5Func.Call([]cty.Value{v}) }, "5eb63bbbe01eeed093cb22bb8f5acdc3"},
		{"sha1", func(v cty.Value) (cty.Value, error) { return sha1Func.Call([]cty.Value{v}) }, "2aae6c35c94fcfb415dbe95f408b9ce91ee846ed"},
		{"sha256", func(v cty.Value) (cty.Value, error) { return sha256Func.Call([]cty.Value{v}) }, "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"},
		{"sha512", func(v cty.Value) (cty.Value, error) { return sha512Func.Call([]cty.Value{v}) }, "309ecc489c12d6eb4cc40f50c902f2b4d0ed77ee511a7c7a9bcd3ca86d4cd86f989dd35bc5ff499670da34255b45b0cfd830e81f605dcf7dc5542e93ae9cd76f"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.fn(cty.StringVal("hello world"))
			if err != nil {
				t.Fatal(err)
			}
			if got.AsString() != tc.want {
				t.Errorf("%s(\"hello world\") = %q, want %q", tc.name, got.AsString(), tc.want)
			}
		})
	}
}

func TestUrlGetFunc(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("hello"))
		case "/bad":
			http.Error(w, "boom", 500)
		}
	}))
	defer srv.Close()

	urlGet := urlGetFunc(true)
	got, err := urlGet.Call([]cty.Value{cty.StringVal(srv.URL + "/ok")})
	if err != nil {
		t.Fatalf("url_get: %v", err)
	}
	if got.AsString() != "hello" {
		t.Errorf("got %q, want hello", got.AsString())
	}

	if _, err := urlGet.Call([]cty.Value{cty.StringVal(srv.URL + "/bad")}); err == nil {
		t.Error("expected error for HTTP 500")
	}
}

func TestUrlGetFunc_TooLargeIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("a", 10<<20+1)))
	}))
	defer srv.Close()

	_, err := urlGetFunc(true).Call([]cty.Value{cty.StringVal(srv.URL)})
	if err == nil || !strings.Contains(err.Error(), "10 MiB") {
		t.Errorf("err = %v, want error about the 10 MiB limit", err)
	}
}

func TestExecFunc_RunsInConfigDir(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(writeHCL(t, dir, `locals { wd = exec("pwd") }`), Options{AllowExec: true})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got, _ := filepath.EvalSymlinks(cfg.Locals["wd"].AsString())
	want, _ := filepath.EvalSymlinks(dir)
	if got != want {
		t.Errorf("exec(\"pwd\") = %q, want config dir %q", got, want)
	}
}

// Without --allow-net, url_get must fail without making a request, including
// when wrapped in try()/can().
func TestUrlGetFunc_DisabledByDefault(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("leaked"))
	}))
	defer srv.Close()

	_, err := urlGetFunc(false).Call([]cty.Value{cty.StringVal(srv.URL)})
	if err == nil || !strings.Contains(err.Error(), "--allow-net") {
		t.Errorf("url_get disabled: err = %v, want --allow-net hint", err)
	}

	dir := t.TempDir()
	hcl := `
locals {
  body = try(url_get("` + srv.URL + `"), "fallback")
  ok   = can(url_get("` + srv.URL + `"))
}
`
	cfg, err := Load(writeHCL(t, dir, hcl), Options{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Locals["body"].AsString(); got != "fallback" {
		t.Errorf("body = %q, want fallback", got)
	}
	if cfg.Locals["ok"].True() {
		t.Error("can(url_get(...)) = true without --allow-net")
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("server received %d request(s) without --allow-net", n)
	}

	cfg, err = Load(writeHCL(t, dir, hcl), Options{AllowNet: true})
	if err != nil {
		t.Fatalf("Load(AllowNet): %v", err)
	}
	if got := cfg.Locals["body"].AsString(); got != "leaked" {
		t.Errorf("body with AllowNet = %q, want leaked", got)
	}
}

func TestTypeFunc(t *testing.T) {
	cases := []struct {
		name string
		in   cty.Value
		want string
	}{
		{"string", cty.StringVal("x"), "string"},
		{"number", cty.NumberIntVal(1), "number"},
		{"bool", cty.True, "bool"},
		{"list", cty.ListVal([]cty.Value{cty.StringVal("a")}), "list of string"},
		{"object", cty.ObjectVal(map[string]cty.Value{"k": cty.StringVal("v")}), `object`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := typeFunc.Call([]cty.Value{tc.in})
			if err != nil {
				t.Fatalf("type: %v", err)
			}
			if got.AsString() != tc.want {
				t.Errorf("type(%v) = %q, want %q", tc.in, got.AsString(), tc.want)
			}
		})
	}
}

func TestGetPlatformFunc(t *testing.T) {
	got, err := getPlatformFunc.Call(nil)
	if err != nil {
		t.Fatalf("get_platform: %v", err)
	}
	if got.AsString() != runtime.GOOS {
		t.Errorf("get_platform() = %q, want %q", got.AsString(), runtime.GOOS)
	}
}

// Smoke test for stdlib-backed functions to confirm wiring.
func TestLengthFunc(t *testing.T) {
	hcl := `
locals {
  str    = length("héllo")
  object = length({ a = 1, b = 2 })
  map    = length(zipmap(["a", "b", "c"], [1, 2, 3]))
  list   = length(split(",", "a,b,c,d"))
  tuple  = length([1, "x"])
}
template "t" {
  source      = "x.j2"
  destination = "x.out"
}
`
	cfg, err := Load(writeHCL(t, t.TempDir(), hcl), Options{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for name, want := range map[string]int64{"str": 5, "object": 2, "map": 3, "list": 4, "tuple": 2} {
		if got := ToGo(cfg.Locals[name]); got != want {
			t.Errorf("length(%s) = %v, want %d", name, got, want)
		}
	}

	_, err = Load(writeHCL(t, t.TempDir(), `locals { n = length(1) }`), Options{})
	if err == nil {
		t.Error("length(1): expected error, got nil")
	}
}

func TestStdlibWiring(t *testing.T) {
	dir := t.TempDir()
	hcl := `
locals {
  ranged    = range(0, 3)
  sorted    = sort(["c", "a", "b"])
  zipped    = zipmap(["a", "b"], [1, 2])
  flat      = flatten([[1, 2], [3], [4, 5]])
  picked    = element(["x", "y", "z"], 1)
  found     = index(["x", "y", "z"], "y")
  looked_up = lookup({ a = "alpha", b = "beta" }, "missing", "default")
}
template "t" {
  source      = "x.j2"
  destination = "x.out"
  values = {
    ranged    = local.ranged
    sorted    = local.sorted
    zipped    = local.zipped
    flat      = local.flat
    picked    = local.picked
    found     = local.found
    looked_up = local.looked_up
  }
}
`
	cfg, err := Load(writeHCL(t, dir, hcl), Options{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := func(name string) any { return ToGo(cfg.Locals[name]) }
	if !reflect.DeepEqual(got("ranged"), []any{int64(0), int64(1), int64(2)}) {
		t.Errorf("range = %v", got("ranged"))
	}
	if !reflect.DeepEqual(got("sorted"), []any{"a", "b", "c"}) {
		t.Errorf("sort = %v", got("sorted"))
	}
	if !reflect.DeepEqual(got("zipped"), map[string]any{"a": int64(1), "b": int64(2)}) {
		t.Errorf("zipmap = %v", got("zipped"))
	}
	if !reflect.DeepEqual(got("flat"), []any{int64(1), int64(2), int64(3), int64(4), int64(5)}) {
		t.Errorf("flatten = %v", got("flat"))
	}
	if got("picked") != "y" {
		t.Errorf("element = %v", got("picked"))
	}
	if got("found") != int64(1) {
		t.Errorf("index = %v", got("found"))
	}
	if got("looked_up") != "default" {
		t.Errorf("lookup = %v", got("looked_up"))
	}
}

func TestDeepMergeFunc_NestedOverride(t *testing.T) {
	// Later args win on conflicting scalar leaves; nested objects are merged
	// recursively rather than replaced wholesale.
	a := cty.ObjectVal(map[string]cty.Value{
		"db": cty.ObjectVal(map[string]cty.Value{
			"host": cty.StringVal("a-host"),
			"port": cty.NumberIntVal(5432),
		}),
		"feature_x": cty.True,
	})
	b := cty.ObjectVal(map[string]cty.Value{
		"db": cty.ObjectVal(map[string]cty.Value{
			"host": cty.StringVal("b-host"),
		}),
		"feature_y": cty.False,
	})
	got, err := deepMergeFunc.Call([]cty.Value{a, b})
	if err != nil {
		t.Fatalf("deep_merge: %v", err)
	}
	m := ToGo(got).(map[string]any)
	db := m["db"].(map[string]any)
	if db["host"] != "b-host" {
		t.Errorf("db.host = %v, want b-host", db["host"])
	}
	if db["port"] != int64(5432) {
		t.Errorf("db.port = %v, want 5432 (preserved from a)", db["port"])
	}
	if m["feature_x"] != true || m["feature_y"] != false {
		t.Errorf("features = %v / %v", m["feature_x"], m["feature_y"])
	}
}

func TestDeepMergeFunc_SliceOverwriteByDefault(t *testing.T) {
	a := cty.ObjectVal(map[string]cty.Value{
		"items": cty.TupleVal([]cty.Value{cty.StringVal("x"), cty.StringVal("y")}),
	})
	b := cty.ObjectVal(map[string]cty.Value{
		"items": cty.TupleVal([]cty.Value{cty.StringVal("z")}),
	})
	got, err := deepMergeFunc.Call([]cty.Value{a, b})
	if err != nil {
		t.Fatalf("deep_merge: %v", err)
	}
	items := ToGo(got).(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0] != "z" {
		t.Errorf("items = %v, want [z]", items)
	}
}

func TestDeepMergeFunc_AppendSlices(t *testing.T) {
	a := cty.ObjectVal(map[string]cty.Value{
		"items": cty.TupleVal([]cty.Value{cty.StringVal("x"), cty.StringVal("y")}),
	})
	b := cty.ObjectVal(map[string]cty.Value{
		"items": cty.TupleVal([]cty.Value{cty.StringVal("z")}),
	})
	opts := cty.ObjectVal(map[string]cty.Value{
		"append_slices": cty.True,
	})
	got, err := deepMergeFunc.Call([]cty.Value{opts, a, b})
	if err != nil {
		t.Fatalf("deep_merge: %v", err)
	}
	items := ToGo(got).(map[string]any)["items"].([]any)
	want := []any{"x", "y", "z"}
	if !reflect.DeepEqual(items, want) {
		t.Errorf("items = %v, want %v", items, want)
	}
}

func TestDeepMergeFunc_MergeSliceItems(t *testing.T) {
	// merge_slice_items deep-copies the source slice into the destination,
	// element by element. With WithOverride that ends up replacing dst's
	// elements with src's at each index covered by src.
	a := cty.ObjectVal(map[string]cty.Value{
		"items": cty.TupleVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("a"), "qty": cty.NumberIntVal(1)}),
			cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("b"), "qty": cty.NumberIntVal(2)}),
		}),
	})
	b := cty.ObjectVal(map[string]cty.Value{
		"items": cty.TupleVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("A"), "qty": cty.NumberIntVal(10)}),
		}),
	})
	opts := cty.ObjectVal(map[string]cty.Value{
		"merge_slice_items": cty.True,
	})
	got, err := deepMergeFunc.Call([]cty.Value{opts, a, b})
	if err != nil {
		t.Fatalf("deep_merge: %v", err)
	}
	items := ToGo(got).(map[string]any)["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("items empty: %v", items)
	}
	first := items[0].(map[string]any)
	if first["name"] != "A" || first["qty"] != int64(10) {
		t.Errorf("items[0] = %v, want name=A qty=10", first)
	}
}

func TestDeepMergeFunc_OptsHeuristicDetection(t *testing.T) {
	// A leading object whose keys aren't all option names must be merged,
	// not interpreted as opts.
	notOpts := cty.ObjectVal(map[string]cty.Value{
		"append_slices": cty.True, // looks like an opt key...
		"something":     cty.StringVal("extra"),
	})
	b := cty.ObjectVal(map[string]cty.Value{"a": cty.NumberIntVal(1)})
	got, err := deepMergeFunc.Call([]cty.Value{notOpts, b})
	if err != nil {
		t.Fatalf("deep_merge: %v", err)
	}
	m := ToGo(got).(map[string]any)
	if m["append_slices"] != true {
		t.Errorf("append_slices not merged in: %v", m)
	}
	if m["something"] != "extra" {
		t.Errorf("something not merged in: %v", m)
	}
}

func TestDeepMergeFunc_EmptyOptsIsNoop(t *testing.T) {
	a := cty.ObjectVal(map[string]cty.Value{"a": cty.NumberIntVal(1)})
	got, err := deepMergeFunc.Call([]cty.Value{cty.EmptyObjectVal, a})
	if err != nil {
		t.Fatalf("deep_merge: %v", err)
	}
	m := ToGo(got).(map[string]any)
	if m["a"] != int64(1) || len(m) != 1 {
		t.Errorf("result = %v, want only {a:1}", m)
	}
}

func TestDeepMergeFunc_NonMapArgumentFails(t *testing.T) {
	_, err := deepMergeFunc.Call([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{"a": cty.NumberIntVal(1)}),
		cty.StringVal("not a map"),
	})
	if err == nil {
		t.Fatal("expected error for non-map argument, got nil")
	}
}

func TestDeepMergeFunc_LeadingOptsWithExpansion(t *testing.T) {
	// End-to-end: parse HCL using the real Load() and verify deep_merge
	// works with leading opts followed by a tuple expanded via `...`.
	dir := t.TempDir()
	hcl := `
locals {
  parts = [
    { items = ["a"] },
    { items = ["b"] },
    { items = ["c"] },
  ]
  merged = deep_merge({ append_slices = true }, local.parts...)
}

template "t" {
  source      = "x.j2"
  destination = "x.out"
  values = {
    out = local.merged
  }
}
`
	path := writeHCL(t, dir, hcl)
	cfg, err := Load(path, Options{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	merged := ToGo(cfg.Locals["merged"]).(map[string]any)
	items := merged["items"].([]any)
	want := []any{"a", "b", "c"}
	if !reflect.DeepEqual(items, want) {
		t.Errorf("items = %v, want %v", items, want)
	}
}

func TestDeepMergeFunc_NonBoolOptValueTreatedAsMap(t *testing.T) {
	// A leading object that has only opt-named keys but non-bool values is
	// NOT opts; it should be merged as data.
	stringyOpt := cty.ObjectVal(map[string]cty.Value{
		"append_slices": cty.StringVal("true"),
	})
	b := cty.ObjectVal(map[string]cty.Value{"x": cty.NumberIntVal(1)})
	got, err := deepMergeFunc.Call([]cty.Value{stringyOpt, b})
	if err != nil {
		t.Fatalf("deep_merge: %v", err)
	}
	m := ToGo(got).(map[string]any)
	if m["append_slices"] != "true" {
		t.Errorf("stringy opt should have been merged: %v", m)
	}
}
