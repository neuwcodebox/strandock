package server

import (
	"strings"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestCompactIdentifiersDuringRollingUpgrade(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now().UTC()
	c.now = func() time.Time { return now }
	code, err := c.issueCode(ctx)
	if err != nil || len(code) != 32 {
		t.Fatalf("registration code: %q %v", code, err)
	}
	cred, err := c.Register(ctx, protocol.Registration{Code: code, Name: "worker", Description: "rolling upgrade"})
	if err != nil || len(cred.ID) != 13 || len(cred.Token) != 64 {
		t.Fatalf("registration failed or weakened credentials: %v", err)
	}
	report := func(short bool) {
		t.Helper()
		_, err := c.Poll(ctx, cred.ID, cred.Token, protocol.Poll{
			Protocol: protocol.Version, Worker: protocol.Worker{ID: cred.ID, Name: "worker", ShortThreadIDs: short, Slots: 32, Providers: []protocol.Provider{{Name: "codex", Ready: true}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	start := func(key string) StartResult {
		t.Helper()
		v, err := c.Start(ctx, protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "test", RequestID: key})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	report(false)
	old := start("before")
	if len(old.ThreadID) != 32 || len(old.ExecutionID) != 13 {
		t.Fatal("old worker must receive legacy workspace ID")
	}
	report(true)
	next := start("after")
	if len(next.ThreadID) != 13 || !protocol.ValidThreadID(next.ThreadID) || len(next.ExecutionID) != 13 {
		t.Fatal("new worker must receive compact IDs")
	}
	if got := start("before"); got != old {
		t.Fatal("legacy request identity changed")
	}
	if got := start("after"); got != next {
		t.Fatal("compact request identity changed")
	}
	draft, err := c.createDraft(ctx, Draft{Start: &protocol.Start{WorkerID: cred.ID, Provider: "codex", Prompt: "draft", RequestID: "draft"}})
	if err != nil || len(draft.ID) != 13 {
		t.Fatalf("compact draft: %v", err)
	}
	if err := c.AuthenticateWorker(ctx, cred.ID, cred.Token); err != nil {
		t.Fatal(err)
	}
}

func TestCompactIDCollisionDoesNotOverwriteExistingObject(t *testing.T) {
	c, ctx := newLimitedCore(t)
	err := c.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.Put("threads", "existing", "preserve"); err != nil {
			return err
		}
		calls := 0
		id, err := allocateID(tx, "threads", func() string {
			calls++
			if calls == 1 {
				return "existing"
			}
			return "new"
		})
		if err != nil || id != "new" {
			t.Fatalf("collision allocation: %q %v", id, err)
		}
		var value string
		if err := tx.Get("threads", "existing", &value); err != nil || value != "preserve" {
			t.Fatalf("existing object was changed: %q %v", value, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestThreadIDValidation(t *testing.T) {
	fresh := protocol.ShortID()
	if len(fresh) != 13 || !protocol.ValidThreadID(fresh) || !protocol.ValidThreadID(protocol.ID()) {
		t.Fatal("generated ID rejected")
	}
	for _, bad := range []string{"../" + fresh, strings.ToUpper(fresh), "xxxxxxxxxxxxx", "a/bcdefghijkl", "bad", strings.Repeat("x", 32)} {
		if protocol.ValidThreadID(bad) {
			t.Fatalf("unsafe ID accepted: %q", bad)
		}
	}
}
