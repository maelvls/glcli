//go:build unix

package skills

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A FIFO in an installed skill must make the comparison fail at once, not
// block on a read that no writer ever ends.
func TestReadFilesRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	if err := os.Symlink("pipe", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	_, err := readFiles(os.DirFS(dir))
	if err == nil || !strings.Contains(err.Error(), "is not a regular file") {
		t.Fatalf("readFiles with a FIFO: err = %v, want \"is not a regular file\"", err)
	}
	if err := os.Remove(filepath.Join(dir, "pipe")); err != nil {
		t.Fatal(err)
	}
	// The symlink now points to nothing: still an error, not a hang.
	if _, err := readFiles(os.DirFS(dir)); err == nil {
		t.Fatal("readFiles with a dangling symlink: want an error")
	}
}
