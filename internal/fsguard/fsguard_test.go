package fsguard

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// setup creates <tmp>/root (the config dir) and <tmp>/outside/secret, and
// returns (root, outside).
func setup(t *testing.T) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "root")
	outside := filepath.Join(tmp, "outside")
	for _, d := range []string{root, outside, filepath.Join(root, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(outside, "secret"), "s3cr3t")
	mustWrite(t, filepath.Join(root, "sub", "inside.txt"), "ok")
	return root, outside
}

func mustWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
}

func open(t *testing.T, dir string, unrestricted bool) *Guard {
	t.Helper()
	g, err := Open(dir, unrestricted)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func wantOutside(t *testing.T, err error) {
	t.Helper()
	var oe *OutsideError
	if !errors.As(err, &oe) {
		t.Fatalf("err = %v (%T), want *OutsideError", err, err)
	}
}

func TestReadFile_InsideAllowed(t *testing.T) {
	root, _ := setup(t)
	g := open(t, root, false)
	for _, p := range []string{
		"sub/inside.txt",
		"sub/../sub/inside.txt",
		filepath.Join(root, "sub", "inside.txt"), // absolute but inside
	} {
		b, err := g.ReadFile(p)
		if err != nil {
			t.Errorf("ReadFile(%q): %v", p, err)
			continue
		}
		if string(b) != "ok" {
			t.Errorf("ReadFile(%q) = %q, want ok", p, b)
		}
	}
}

func TestReadFile_LexicalEscapeRejected(t *testing.T) {
	root, outside := setup(t)
	g := open(t, root, false)
	for _, p := range []string{
		"../outside/secret",
		"sub/../../outside/secret",
		filepath.Join(outside, "secret"),
		"/etc/passwd",
	} {
		_, err := g.ReadFile(p)
		wantOutside(t, err)
	}
}

func TestReadFile_SymlinkEscapeRejected(t *testing.T) {
	root, _ := setup(t)
	mustSymlink(t, filepath.Join("..", "outside", "secret"), filepath.Join(root, "file-link"))
	mustSymlink(t, filepath.Join("..", "outside"), filepath.Join(root, "dir-link"))
	g := open(t, root, false)

	for _, p := range []string{"file-link", "dir-link/secret"} {
		b, err := g.ReadFile(p)
		if err == nil {
			t.Errorf("ReadFile(%q) = %q, want error", p, b)
			continue
		}
		wantOutside(t, err)
	}
}

func TestReadFile_SymlinkInsideAllowed(t *testing.T) {
	root, _ := setup(t)
	mustSymlink(t, filepath.Join("sub", "inside.txt"), filepath.Join(root, "link"))
	g := open(t, root, false)
	b, err := g.ReadFile("link")
	if err != nil || string(b) != "ok" {
		t.Errorf("ReadFile(link) = %q, %v; want ok", b, err)
	}
}

func TestWriteFile_InsideCreatesParents(t *testing.T) {
	root, _ := setup(t)
	g := open(t, root, false)
	if err := g.WriteFile("out/a/b.txt", []byte("hi"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "out", "a", "b.txt"))
	if err != nil || string(b) != "hi" {
		t.Errorf("written file = %q, %v", b, err)
	}
}

func TestWriteFile_EscapesRejected(t *testing.T) {
	root, outside := setup(t)
	mustSymlink(t, filepath.Join("..", "outside"), filepath.Join(root, "dir-link"))
	// Dangling symlink: the target does not exist yet. Following it on write
	// would create a file outside the root.
	mustSymlink(t, filepath.Join("..", "outside", "created"), filepath.Join(root, "dangling"))
	g := open(t, root, false)

	cases := []string{
		"../outside/new",
		filepath.Join(outside, "new"),
		"dir-link/new",
		"dir-link/nested/new",
		"dangling",
	}
	for _, p := range cases {
		err := g.WriteFile(p, []byte("pwned"), 0o644)
		if err == nil {
			t.Errorf("WriteFile(%q) succeeded, want error", p)
			continue
		}
		wantOutside(t, err)
	}

	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "secret" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("outside dir modified: %v", names)
	}
}

func TestWriteFile_GitDirRejected(t *testing.T) {
	root, _ := setup(t)
	git := filepath.Join(root, ".git")
	if err := os.MkdirAll(filepath.Join(git, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(git, "config"), "orig")
	mustWrite(t, filepath.Join(root, "sub", ".git"), "gitdir: ../.git") // submodule-style .git file
	mustSymlink(t, ".git", filepath.Join(root, "g"))
	// Dangling: following it on write would create a new file inside .git.
	mustSymlink(t, filepath.Join(".git", "commondir"), filepath.Join(root, "dangling-git"))
	g := open(t, root, false)

	for _, p := range []string{
		".git/config",
		".git/hooks/pre-commit",
		".GIT/config",  // case-insensitive filesystems map this to .git
		".git./config", // so does Windows, which drops trailing dots
		"sub/.git",
		"g/config",
		"g/hooks/pre-commit",
		"dangling-git",
	} {
		if err := g.WriteFile(p, []byte("pwned"), 0o644); !errors.Is(err, ErrGitDir) {
			t.Errorf("WriteFile(%q) err = %v, want ErrGitDir", p, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(git, "config")); string(b) != "orig" {
		t.Errorf(".git/config modified: %q", b)
	}
	for _, name := range []string{"commondir", filepath.Join("hooks", "pre-commit")} {
		if _, err := os.Lstat(filepath.Join(git, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf(".git/%s exists after refused write (err = %v)", name, err)
		}
	}

	if err := open(t, root, true).WriteFile(".git/config", []byte("ok"), 0o644); err != nil {
		t.Errorf("unrestricted WriteFile(.git/config): %v", err)
	}
}

func TestStat(t *testing.T) {
	root, outside := setup(t)
	g := open(t, root, false)
	if _, err := g.Stat("sub/inside.txt"); err != nil {
		t.Errorf("Stat inside: %v", err)
	}
	if _, err := g.Stat("missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat missing: err = %v, want ErrNotExist", err)
	}
	_, err := g.Stat(filepath.Join(outside, "secret"))
	wantOutside(t, err)
}

func TestFS(t *testing.T) {
	root, _ := setup(t)
	mustSymlink(t, filepath.Join("..", "..", "outside"), filepath.Join(root, "sub", "escape"))
	g := open(t, root, false)

	fsys, err := g.FS("sub")
	if err != nil {
		t.Fatalf("FS(sub): %v", err)
	}
	if b, err := fs.ReadFile(fsys, "inside.txt"); err != nil || string(b) != "ok" {
		t.Errorf("read via FS = %q, %v", b, err)
	}
	if _, err := fs.ReadFile(fsys, "escape/secret"); err == nil {
		t.Error("FS followed a symlink outside the root")
	}

	_, err = g.FS("..")
	wantOutside(t, err)
}

func TestUnrestricted(t *testing.T) {
	root, outside := setup(t)
	g := open(t, root, true)
	if err := g.Check("../outside/secret"); err != nil {
		t.Errorf("Check: %v", err)
	}
	b, err := g.ReadFile("../outside/secret")
	if err != nil || string(b) != "s3cr3t" {
		t.Errorf("ReadFile = %q, %v", b, err)
	}
	if err := g.WriteFile(filepath.Join(outside, "x", "new"), []byte("y"), 0o644); err != nil {
		t.Errorf("WriteFile: %v", err)
	}
}

func TestCheck(t *testing.T) {
	root, _ := setup(t)
	g := open(t, root, false)
	for _, p := range []string{".", "a", "a/b/../c", filepath.Join(root, "x")} {
		if err := g.Check(p); err != nil {
			t.Errorf("Check(%q): %v", p, err)
		}
	}
	for _, p := range []string{"..", "../x", "a/../../x", "/tmp/x"} {
		wantOutside(t, g.Check(p))
	}
}
