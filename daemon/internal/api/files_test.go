package api

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveEditPath(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)

	ok := []string{"a.txt", "sub/b.py", "notes/todo.md", "sub/./x", "x//y"}
	for _, p := range ok {
		if _, err := resolveEditPath(dir, p); err != nil {
			t.Errorf("want ok %q, got %v", p, err)
		}
	}

	bad := []string{
		"", "/etc/passwd", "~/x", "../x", "sub/../../x",
		".env", ".ssh/id_rsa", "sub/.hidden", ".git/config",
		"id_rsa", "sub/id_ed25519", "a\\b",
	}
	for _, p := range bad {
		if got, err := resolveEditPath(dir, p); err == nil {
			t.Errorf("want reject %q, got %v", p, got)
		}
	}

	// Symlink escape out of the session dir must be refused.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	os.WriteFile(outside, []byte("x"), 0o644)
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	if _, err := resolveEditPath(dir, "link.txt"); err == nil {
		t.Error("symlink escape must be refused")
	}

	// Hard link: a real file that also lives outside the session.
	hard := filepath.Join(dir, "hard.txt")
	if err := os.Link(outside, hard); err != nil {
		t.Skip("hard links unavailable")
	}
	if _, err := resolveEditPath(dir, "hard.txt"); err == nil {
		t.Error("hard-link escape must be refused")
	}
}

func TestBinarySniff(t *testing.T) {
	if binarySniff([]byte("hello world\n")) {
		t.Error("text flagged binary")
	}
	if !binarySniff([]byte{1, 2, 0, 3}) {
		t.Error("NUL not detected")
	}
	if !binarySniff([]byte{0xff, 0xfe, 0xfd}) {
		t.Error("invalid utf-8 flagged as text")
	}
}
