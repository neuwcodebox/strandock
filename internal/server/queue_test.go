package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestOfflineExpiryAndNotification(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "server.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := NewCore(db)
	ctx := context.Background()
	code, err := c.issueCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w, err := c.Register(ctx, protocol.Registration{Code: code, Name: "worker", Description: "offline worker"})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.saveHook(ctx, Hook{ID: "default", URL: "https://example.com/hook", Secret: "01234567890123456789012345678901"}); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour)
	result, err := c.Start(ctx, protocol.Start{WorkerID: w.ID, Provider: "codex", Prompt: "test", RequestID: "test-request", OfflineUntil: &until})
	if err != nil {
		t.Fatal(err)
	}
	// Advance the expiry in the persisted command without sleeping.
	if err = db.Update(ctx, func(tx *store.Tx) error {
		cs, e := store.List[protocol.Command](tx, "commands")
		if e != nil {
			return e
		}
		expired := time.Now().Add(-time.Second)
		cs[0].ExpiresAt = &expired
		return tx.Put("commands", cs[0].ID, cs[0])
	}); err != nil {
		t.Fatal(err)
	}
	if err = c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if err = c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := c.read(ctx, result.ThreadID, result.ExecutionID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if v.Execution.State != "failed" || len(v.Deliveries) != 1 || v.Deliveries[0].Delivered {
		t.Fatalf("unexpected result: %+v", v)
	}
	if len(v.Events) != 2 || v.Events[0].Type != "thread.execution.queued" || v.Events[1].Type != "thread.execution.failed" {
		t.Fatalf("unexpected events: %+v", v.Events)
	}
}
