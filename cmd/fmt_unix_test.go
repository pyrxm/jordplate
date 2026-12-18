//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestFormatHCLFile_FailedWriteKeepsOriginal(t *testing.T) {
	// A write that fails partway (here over the file size limit, as with a
	// full disk) must not leave the user's config truncated.
	path := filepath.Join(t.TempDir(), "config.hcl")
	messy := messyHCL + strings.Repeat("# padding\n", 50)
	writeFileT(t, path, messy)

	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skipf("getrlimit: %v", err)
	}
	limited := old
	limited.Cur = 64
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited); err != nil {
		t.Skipf("setrlimit: %v", err)
	}
	_, err := formatHCLFile(path, false)
	if rerr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); rerr != nil {
		t.Fatalf("restore rlimit: %v", rerr)
	}

	if err == nil {
		t.Fatal("expected the write to fail over the size limit")
	}
	got, rerr := os.ReadFile(path)
	if rerr != nil || string(got) != messy {
		t.Errorf("original changed by a failed write: %d of %d bytes left, %v", len(got), len(messy), rerr)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("temporary file left behind: %d entries", len(entries))
	}
}

func TestFormatHCLFile_KeepsSymlinkAndMode(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.hcl")
	writeFileT(t, real, messyHCL)
	if err := os.Chmod(real, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.hcl")
	if err := os.Symlink("real.hcl", link); err != nil {
		t.Fatal(err)
	}
	if _, err := formatHCLFile(link, false); err != nil {
		t.Fatalf("formatHCLFile: %v", err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("link.hcl is no longer a symlink (%v)", err)
	}
	fi, err := os.Stat(real)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("real.hcl mode = %v, %v; want 0600", fi.Mode().Perm(), err)
	}
	if got, _ := os.ReadFile(real); string(got) != cleanHCL {
		t.Errorf("real.hcl not formatted:\n%s", got)
	}
}
