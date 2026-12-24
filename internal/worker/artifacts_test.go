package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestPrestartAttachmentReplayRepairsOnlyExactPrefix(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const name = "input.txt"
	files := []protocol.FileInput{{Path: name, Data: []byte("original attachment")}}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := writeAttachmentFiles(root, files, true); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(b) != "original attachment" {
			t.Fatalf("attachment replay: %q %v", b, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeAttachmentFiles(root, files, true); err == nil {
		t.Fatal("different existing content overwritten")
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(b) != "changed" {
		t.Fatalf("existing data modified: %q %v", b, err)
	}
}

func TestPrestartRepairDoesNotWriteThroughHardlink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	original := filepath.Join(outside, "original.txt")
	if err := os.WriteFile(original, []byte("ori"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(original, filepath.Join(dir, "attachment.txt")); err != nil {
		t.Skip("hard links unavailable")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := writeAttachmentFiles(root, []protocol.FileInput{{Path: "attachment.txt", Data: []byte("original")}}, true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(original); err != nil || string(b) != "ori" {
		t.Fatalf("external hardlink modified: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "attachment.txt")); err != nil || string(b) != "original" {
		t.Fatalf("repaired data: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, attachmentStageDir)); !os.IsNotExist(err) {
		t.Fatalf("staging directory not removed: %v", err)
	}
}

func TestAttachmentFanoutRejectedBeforeCreatingAnything(t *testing.T) {
	dir := t.TempDir()
	var files []protocol.FileInput
	for i := 0; i <= protocol.MaxAttachmentFiles; i++ {
		files = append(files, protocol.FileInput{Path: fmt.Sprintf("empty-%d", i)})
	}
	if err := writeAttachments(dir, files); err == nil {
		t.Fatal("empty file fanout accepted")
	}
	files = nil
	for i := 0; i < protocol.MaxAttachmentFiles; i++ {
		files = append(files, protocol.FileInput{Path: fmt.Sprintf("%d/a/b/c/file", i)})
	}
	if err := writeAttachments(dir, files); err == nil {
		t.Fatal("directory fanout accepted")
	}
	for _, files := range [][]protocol.FileInput{
		{{Path: strings.Repeat("a/", protocol.MaxAttachmentDepth) + "file"}},
		{{Path: "folder"}, {Path: "folder/file"}},
		{{Path: "Folder/a"}, {Path: "folder/b"}},
		{{Path: "foo"}, {Path: "Foo"}},
		{{Path: "good"}, {Path: protocol.AttachmentStageDir + "/bad"}},
	} {
		if err := writeAttachments(dir, files); err == nil {
			t.Fatalf("unsafe plan accepted: %+v", files)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("invalid plans partially staged: %v %v", entries, err)
	}
}
