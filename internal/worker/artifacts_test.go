package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func TestAttachmentBoundary(t *testing.T) {
	dir := t.TempDir()
	if e := writeAttachments(dir, []protocol.FileInput{{Path: "nested/note.txt", Data: []byte("hello")}}); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(dir, "nested", "note.txt"))
	if e != nil || string(b) != "hello" {
		t.Fatalf("file %q %v", b, e)
	}
	for _, p := range []string{"../escape", "/absolute", "nested/../../escape", "C:/Windows/x", "nested\\escape"} {
		if e := writeAttachments(dir, []protocol.FileInput{{Path: p, Data: []byte("x")}}); e == nil {
			t.Fatal("unsafe path allowed", p)
		}
	}
	if e := writeAttachments(dir, []protocol.FileInput{{Path: "nested/note.txt", Data: []byte("overwrite")}}); e == nil {
		t.Fatal("existing file overwritten")
	}
}

func TestWorkspaceRootCannotBeReplacedBySymlink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	id := protocol.ID()
	if err := os.Symlink(outside, filepath.Join(root, id)); err != nil {
		t.Skip("symlink unavailable on this system")
	}
	if r, err := openOwnedWorkspace(root, id); err == nil {
		r.Close()
		t.Fatal("external workspace symlink accepted")
	}
	if err := os.Remove(filepath.Join(root, id)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, id), 0700); err != nil {
		t.Fatal(err)
	}
	r, err := openOwnedWorkspace(root, id)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}
