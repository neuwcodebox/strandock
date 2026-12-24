package worker

import (
	"github.com/neuwcodebox/strandock/internal/protocol"
	"os"
	"path/filepath"
	"testing"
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
