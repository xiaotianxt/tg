package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsurePrivateDirExistingDir(t *testing.T) {
	dir := t.TempDir()
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatalf("existing dir: %v", err)
	}
}

func TestEnsurePrivateDirCreatesNested(t *testing.T) {
	nested := filepath.Join(t.TempDir(), "a", "b", "c")
	if err := EnsurePrivateDir(nested); err != nil {
		t.Fatalf("nested create: %v", err)
	}
	st, err := os.Stat(nested)
	if err != nil || !st.IsDir() {
		t.Fatalf("nested not a dir: %v", err)
	}
}

// A symlink to a directory must be accepted: Mkdir fails with ErrExist, and the
// path resolves to a directory. This is the /tmp -> /private/tmp case that a
// Lstat-only check wrongly rejected.
func TestEnsurePrivateDirSymlinkToDir(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(link); err != nil {
		t.Fatalf("symlink to dir must be accepted: %v", err)
	}
}

// A symlink to a non-directory (or a plain file) must be rejected.
func TestEnsurePrivateDirRejectsFile(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(file); err == nil {
		t.Fatal("an existing file must not be accepted as a private dir")
	}
}
