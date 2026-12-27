package server

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestBinaryResultSurvivesMissingWorkerEventAndExpires(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	other := registeredWorker(t, c, ctx, "other")
	th := readyAndComplete(t, c, ctx, cred, &now, "binary-job")
	now = now.Add(time.Second)
	if _, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, FileTransfer: true}}); err != nil {
		t.Fatal(err)
	}
	ctl := protocol.Control{ThreadID: th.ThreadID, RequestID: "binary-proof", FilePath: "result.txt", ArtifactMode: "download"}
	if err := c.Control(ctx, "artifact", ctl, false); err != nil {
		t.Fatal(err)
	}
	var req artifactRequest
	if err := c.db.Update(ctx, func(tx *store.Tx) error { return tx.Get("artifact_requests", ctl.RequestID, &req) }); err != nil {
		t.Fatal(err)
	}
	payload := "test bytes"
	rec := binaryRecord{Kind: "artifact", WorkerID: cred.ID, CommandID: req.CommandID, BlobMetadata: protocol.BlobMetadata{ID: req.ID, Size: int64(len(payload)), SHA256: digest(payload)}}
	verify := func(w protocol.Credentials) func(*store.Tx) error {
		return func(tx *store.Tx) error { return c.verifyArtifactUpload(tx, req.ID, w.ID, req.CommandID, w.Token) }
	}
	if _, err := c.putBinary(ctx, rec, strings.NewReader(payload), verify(other)); err == nil {
		t.Fatal("cross-worker upload accepted")
	}
	if _, err := c.putBinary(ctx, rec, strings.NewReader("bad bytes!"), verify(cred)); err == nil {
		t.Fatal("bad file accepted")
	}
	if _, err := c.artifact(ctx, req.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("incomplete upload published")
	}
	if _, err := c.putBinary(ctx, rec, strings.NewReader(payload), verify(cred)); err != nil {
		t.Fatal(err)
	}
	event, err := c.artifact(ctx, req.ID)
	if err != nil || event.Type != "thread.artifact_ready" {
		t.Fatalf("no ready event after durable upload: %v", err)
	}
	// The worker may replay the upload after a lost response. It must not
	// create a second artifact event or replace the durable result.
	if _, err := c.putBinary(ctx, rec, strings.NewReader(payload), verify(cred)); err != nil {
		t.Fatal(err)
	}
	again, err := c.artifact(ctx, req.ID)
	if err != nil || again.ID != event.ID {
		t.Fatal("duplicate artifact completion")
	}
	filename := c.binary.filename(rec.key())
	if _, err = os.Stat(filename); err != nil {
		t.Fatal(err)
	}
	now = now.Add(requestRetention + time.Minute)
	if err = c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired artifact file retained: %v", err)
	}
	if _, err = c.artifact(ctx, req.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired artifact metadata retained: %v", err)
	}
}

func TestBinaryInputRetentionProtectsQueuedExecution(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	if _, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, FileTransfer: true, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}}); err != nil {
		t.Fatal(err)
	}
	add := func(id string) binaryRecord {
		b := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: id, Size: 1, SHA256: digest("x")}}
		if _, err := c.putBinary(ctx, b, strings.NewReader("x"), func(*store.Tx) error { return nil }); err != nil {
			t.Fatal(err)
		}
		return b
	}
	active, orphan := add("active"), add("orphan")
	th, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: "request", Files: []protocol.FileInput{{Path: "data", BlobID: active.ID, Size: active.Size, SHA256: active.SHA256}}})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(uploadRetention + time.Minute)
	if err = c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(c.binary.filename(active.key())); err != nil {
		t.Fatal("active attachment deleted", err)
	}
	if _, err = os.Stat(c.binary.filename(orphan.key())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unassigned upload not reclaimed: %v", err)
	}
	ev := protocol.NewEvent(cred.ID, th.ThreadID, th.ExecutionID, "", "thread.execution.completed", map[string]string{"result": "done"})
	if _, err = c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, FileTransfer: true}, Events: []protocol.Event{ev}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err = c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(c.binary.filename(active.key())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed upload retained: %v", err)
	}
	_, _, err = c.openBinary(context.Background(), active.key(), func(*store.Tx, binaryRecord) error { return nil })
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired upload metadata accessible: %v", err)
	}
}

func TestBinaryCommandsWaitForCompatibleWorker(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	cred := registeredWorker(t, c, ctx, "worker")
	th := readyAndComplete(t, c, ctx, cred, &now, "completed")
	poll := func(capable bool, events ...protocol.Event) protocol.Reply {
		t.Helper()
		now = now.Add(time.Second)
		reply, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, FileTransfer: capable, ShortThreadIDs: capable, Providers: []protocol.Provider{{Name: "codex", Ready: true}}}, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	poll(true)
	ctl := protocol.Control{ThreadID: th.ThreadID, RequestID: "file", FilePath: "result.txt", ArtifactMode: "download"}
	if err := c.Control(ctx, "artifact", ctl, false); err != nil {
		t.Fatal(err)
	}
	b := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: "input", Size: 1, SHA256: digest("x")}}
	if _, err := c.putBinary(ctx, b, strings.NewReader("x"), func(*store.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	streamed, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "file work", RequestID: "streamed", Files: []protocol.FileInput{{Path: "input", BlobID: b.ID, Size: b.Size, SHA256: b.SHA256}}})
	if err != nil {
		t.Fatal(err)
	}
	inline, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "inline work", RequestID: "inline"})
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range poll(false).Commands {
		if cmd.ExecutionID == streamed.ExecutionID || cmd.Control.RequestID == ctl.RequestID {
			t.Fatal("binary command sent to old worker")
		}
	}
	// Work may already have been durably dispatched when an update rolls
	// back. An inline response from an old worker must not poison its poll.
	var cmdID string
	var foundStart, foundInline bool
	for _, cmd := range poll(true).Commands {
		if cmd.Control.RequestID == ctl.RequestID {
			cmdID = cmd.ID
		}
		if cmd.ExecutionID == streamed.ExecutionID {
			foundStart = true
		}
		if cmd.ExecutionID == inline.ExecutionID {
			foundInline = true
		}
	}
	if cmdID == "" || !foundStart || !foundInline {
		t.Fatal("queued commands not delivered after compatible worker returned")
	}
	legacy := protocol.NewEvent(cred.ID, th.ThreadID, th.ExecutionID, "", "thread.artifact_ready", map[string]any{"id": ctl.RequestID, "command_id": cmdID, "name": ctl.FilePath, "data": []byte("legacy")})
	reply := poll(false, legacy)
	if len(reply.EventAcks) != 1 || reply.EventAcks[0] != legacy.ID {
		t.Fatal("legacy response not acknowledged")
	}
	result, err := c.artifact(ctx, ctl.RequestID)
	if err != nil || result.Type != "thread.artifact_failed" {
		t.Fatal("incompatible response was not reported as failure")
	}
}
