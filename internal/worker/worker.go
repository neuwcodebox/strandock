// Package worker runs isolated provider sessions and persists commands/events independently of connectivity.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/release"
	"github.com/neuwcodebox/strandock/internal/store"
)

type record struct {
	Command    protocol.Command
	State      string
	NeedsAck   bool
	CancelOnly bool
	// A positive marker proves the original native Turn has not been sent.
	// Missing/false is deliberately uncertain for journals from older Workers.
	LaunchPending  bool   `json:",omitempty"`
	PreviousTurnID string `json:",omitempty"`
}
type localThread struct {
	Thread protocol.Thread
	Path   string
	Pinned bool
}
type running struct {
	// Worker lifetime is distinct from the execution's own cancellation.
	workerCtx  context.Context
	cancelOnly bool
	session    provider.Session
	cancel     context.CancelFunc
	cmd        protocol.Command
}

func (r *running) shuttingDown() bool {
	return r.workerCtx != nil && r.workerCtx.Err() != nil
}

var ErrUpdateReady = errors.New("verified worker update ready")
var ErrRestartReady = errors.New("worker restart ready")

type Worker struct {
	serverBackpressure bool
	restarting         bool
	restartReady       bool
	controls           map[string]bool
	wg                 sync.WaitGroup
	update             *protocol.Release
	updatePath         string
	updateFailed       map[string]time.Time
	cfg                config.Worker
	db                 *store.DB
	engines            map[string]provider.Engine
	log                *slog.Logger
	version            string
	mu                 sync.Mutex
	live               map[string]*running
	providers          []protocol.Provider
	storageBytes       int64
	storageReserved    int64
	storageReason      string
	queueReason        string
	queueLimits        map[string]queueBudget
	storageMu          sync.Mutex
	workspaceSizes     map[string]int64
}

func New(cfg config.Worker, db *store.DB, engines map[string]provider.Engine, version string, l *slog.Logger) *Worker {
	return &Worker{cfg: cfg, db: db, engines: engines, version: version, log: l, live: map[string]*running{}, controls: map[string]bool{}, updateFailed: map[string]time.Time{}, queueLimits: defaultQueueBudgets()}
}
func (w *Worker) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer func() { cancel(); w.wg.Wait() }()
	if e := os.RemoveAll(w.spoolDirectory()); e != nil {
		return e
	}
	if e := os.MkdirAll(w.cfg.WorkspaceRoot, 0700); e != nil {
		return e
	}
	// Recover interrupted journal records without replaying uncertain side effects.
	if err := w.reconcile(ctx); err != nil {
		return err
	}
	w.wg.Add(2)
	go func() { defer w.wg.Done(); w.probeLoop(ctx) }()
	go func() { defer w.wg.Done(); w.scheduleLoop(ctx, cancel) }()
	var delay = time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := w.connect(ctx)
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, ErrUpdateReady) {
			return err
		}
		w.log.Warn("server disconnected; reconnecting", "error", err)
		if time.Since(started) > 10*time.Second {
			delay = time.Second
		} else if delay < time.Minute {
			delay *= 2
		}
		select {
		case <-ctx.Done():
			break
		case <-time.After(delay/2 + time.Duration(rand.Int64N(int64(delay/2)))):
		}
	}
	// Worker shutdown releases local processes but leaves recoverable execution journals intact; disconnect never cancels them.
	w.mu.Lock()
	if w.restartReady {
		w.mu.Unlock()
		return ErrRestartReady
	}
	for _, r := range w.live {
		r.cancel()
	}
	w.mu.Unlock()
	return ctx.Err()
}
func (w *Worker) reconcile(ctx context.Context) error {
	return w.db.Update(ctx, func(t *store.Tx) error {
		recs, e := store.List[record](t, "commands")
		if e != nil {
			return e
		}
		for _, r := range recs {
			if r.State != "running" {
				continue
			}
			r.State = "done"
			if replayableControl(r.Command) {
				r.State = "pending"
			}
			if r.Command.Kind == "start" || r.Command.Kind == "resume" {
				var loc localThread
				lookupErr := t.Get("local_threads", r.Command.Thread.ID, &loc)
				if lookupErr != nil && !errors.Is(lookupErr, store.ErrNotFound) {
					return lookupErr
				}
				found := lookupErr == nil
				cancelled, expected, err := readCancellation(t, r.Command.ExecutionID)
				if err != nil {
					return err
				}
				if cancelled && expected != "" && (!found || loc.Thread.ExecutionID != r.Command.ExecutionID || loc.Thread.TurnID != expected) {
					if _, err := discardConditionalCancellation(t, r.Command.ExecutionID, expected); err != nil {
						return err
					}
					if _, err := t.Append(protocol.NewEvent(w.cfg.ID, r.Command.Thread.ID, r.Command.ExecutionID, expected, "thread.control_failed", map[string]string{"reason": "turn changed; stale cancellation discarded"})); err != nil {
						return err
					}
					cancelled, expected = false, ""
				}
				r.CancelOnly = cancelled
				if found && loc.Thread.ExecutionID == r.Command.ExecutionID && !protocol.Active(loc.Thread.State) && loc.Thread.State != "queued" && !(cancelled && loc.Thread.Background && loc.Thread.NativeID != "") {
					// A durable terminal result already exists. Only record uncertainty about surviving background work.
					if loc.Thread.Background {
						_, e = t.Append(protocol.NewEvent(w.cfg.ID, loc.Thread.ID, r.Command.ExecutionID, "", "thread.background_unknown", map[string]string{"reason": "worker restarted with background jobs"}))
						if e != nil {
							return e
						}
					}
				} else if found && loc.Thread.ExecutionID == r.Command.ExecutionID && loc.Thread.NativeID != "" && loc.Thread.FilesAvailable {
					if _, statErr := os.Stat(loc.Path); statErr == nil {
						r.State = "pending"
						r.CancelOnly = cancelled
						if cancelled && expected == "" {
							r.Command.Prompt = ""
						}
						r.Command.Kind = "resume"
						r.Command.Recovery = true
						r.Command.Files = nil // Existing native session already owns the attached files.
						for _, q := range loc.Thread.Questions {
							if _, err := t.Append(protocol.NewEvent(w.cfg.ID, loc.Thread.ID, r.Command.ExecutionID, q.TurnID, "thread.request_resolved", map[string]string{"question_id": q.ID})); err != nil {
								return err
							}
						}
						loc.Thread.Questions = nil
						if protocol.Active(loc.Thread.State) || loc.Thread.State == "queued" {
							loc.Thread.State = "recovering"
						}
						loc.Thread.UpdatedAt = time.Now().UTC()
						if err := t.Put("local_threads", loc.Thread.ID, loc); err != nil {
							return err
						}
						r.Command.Thread = loc.Thread
						r.Command.ExpiresAt = nil
						reason := "worker restarting existing provider session; reconcile before continuation"
						if cancelled {
							reason = "worker restarting existing provider session solely to finish cancellation"
						}
						_, e = t.Append(protocol.NewEvent(w.cfg.ID, loc.Thread.ID, r.Command.ExecutionID, "", "thread.execution.recovering", map[string]string{"reason": reason}))
						if e != nil {
							return e
						}
					}
				}
				if r.State == "done" && !cancelled && r.LaunchPending && found && loc.Thread.ExecutionID == r.Command.ExecutionID && loc.Thread.NativeID == "" && protocol.Active(loc.Thread.State) && loc.Thread.FilesAvailable && w.ownedRecoveryPath(loc) && loc.Thread.State != "queued" {
					// The durable start-state write follows attachment staging. The
					// provider setup may have died before saving a native ID, but
					// no model Turn was dispatched. Reuse the prepared workspace.
					r.State = "pending"
					r.Command.Kind = "resume"
					r.Command.Recovery = true
					r.Command.Thread = loc.Thread
					r.Command.Files = nil
					r.Command.ExpiresAt = nil
					loc.Thread.State = "recovering"
					loc.Thread.UpdatedAt = time.Now().UTC()
					if err := t.Put("local_threads", loc.Thread.ID, loc); err != nil {
						return err
					}
					if _, err := t.Append(protocol.NewEvent(w.cfg.ID, loc.Thread.ID, r.Command.ExecutionID, "", "thread.execution.recovering", map[string]string{"reason": "worker restarting before native Turn dispatch"})); err != nil {
						return err
					}
				}
				if r.State == "done" && !cancelled && !r.Command.Recovery && (!found || loc.Thread.ExecutionID != r.Command.ExecutionID || loc.Thread.State == "queued" && loc.Thread.NativeID == "") {
					// No native call can precede the durable start-state write.
					r.State = "pending"
				}
				if r.State == "done" && cancelled && found && loc.Thread.ExecutionID == r.Command.ExecutionID && !protocol.Active(loc.Thread.State) && loc.Thread.Background {
					if _, e = t.Append(protocol.NewEvent(w.cfg.ID, loc.Thread.ID, r.Command.ExecutionID, "", "thread.background_unknown", map[string]string{"reason": "cancellation could not be verified; native session or workspace unavailable"})); e != nil {
						return e
					}
				}
				if r.State == "done" && (!found || loc.Thread.ExecutionID != r.Command.ExecutionID || protocol.Active(loc.Thread.State) || loc.Thread.State == "queued") {
					kind := "thread.execution.blocked"
					if cancelled && (!found || loc.Thread.ExecutionID != r.Command.ExecutionID || loc.Thread.NativeID == "") {
						kind = "thread.execution.interrupted"
					}
					if cancelled && found && loc.Thread.ExecutionID == r.Command.ExecutionID && loc.Thread.NativeID != "" {
						loc.Thread.Background = true
						if _, e = t.Append(protocol.NewEvent(w.cfg.ID, loc.Thread.ID, r.Command.ExecutionID, "", "thread.background_unknown", map[string]string{"reason": "cancellation could not be verified; native session or workspace unavailable"})); e != nil {
							return e
						}
					}
					_, e = t.Append(protocol.NewEvent(w.cfg.ID, r.Command.Thread.ID, r.Command.ExecutionID, "", kind, map[string]string{"reason": "worker restart; native session or workspace could not be safely recovered"}))
					if e != nil {
						return e
					}
					if found && loc.Thread.ExecutionID == r.Command.ExecutionID {
						loc.Thread.State = strings.TrimPrefix(kind, "thread.execution.")
						loc.Thread.Questions = nil
						loc.Thread.UpdatedAt = time.Now().UTC()
						if err := t.Put("local_threads", loc.Thread.ID, loc); err != nil {
							return err
						}
					}
				}
			} else if r.State == "done" {
				// A lost input/approval/steer response cannot safely be replayed
				// into a potentially different native request or Turn.
				if _, err := t.Append(protocol.NewEvent(w.cfg.ID, r.Command.Thread.ID, r.Command.ExecutionID, r.Command.Control.TurnID, "thread.control_failed", map[string]string{"reason": "worker restarted before confirming control; inspect current execution"})); err != nil {
					return err
				}
			}
			if r.State == "done" {
				r.compact()
			}
			if e = t.Put("commands", r.Command.ID, r); e != nil {
				return e
			}
		}
		return nil
	})
}
func (w *Worker) probeLoop(ctx context.Context) {
	for {
		var ps []protocol.Provider
		for _, e := range w.engines {
			func() {
				defer func() {
					if recover() != nil {
						w.log.Error("provider probe panic")
					}
				}()
				probe, cancel := context.WithTimeout(ctx, 35*time.Second)
				defer cancel()
				ps = append(ps, e.Probe(probe))
			}()
		}
		w.mu.Lock()
		w.providers = ps
		w.mu.Unlock()
		if e := w.cleanInactive(ctx, ""); e != nil && ctx.Err() == nil {
			w.log.Warn("workspace maintenance deferred", "error", e)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(60 * time.Second):
		}
	}
}
func (w *Worker) connect(ctx context.Context) error {
	u, err := url.Parse(w.cfg.Server)
	if err != nil {
		return err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/worker/connect"
	hdr := http.Header{"Authorization": {"Bearer " + w.cfg.Token}, "X-Worker-ID": {w.cfg.ID}}
	dial, cancel := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dial, u.String(), &websocket.DialOptions{HTTPHeader: hdr})
	cancel()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(protocol.MaxMessage)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		p, err := w.poll(ctx)
		if err != nil {
			return err
		}
		call, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = wsjson.Write(call, conn, p)
		var reply protocol.Reply
		if err == nil {
			err = wsjson.Read(call, conn, &reply)
		}
		cancel()
		if err != nil {
			return err
		}
		if reply.Protocol != protocol.Version {
			return errors.New("incompatible server protocol")
		}
		if err = w.accept(ctx, reply); err != nil {
			return err
		}
		if home := os.Getenv("STRANDOCK_HOME"); home != "" {
			_ = os.WriteFile(filepath.Join(home, "worker-ready"), []byte(w.version), 0600)
		}
		if err = w.checkUpdate(ctx, reply.Release); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
func (w *Worker) poll(ctx context.Context) (protocol.Poll, error) {
	w.mu.Lock()
	info := protocol.Worker{ShortThreadIDs: true, FileTransfer: true, ID: w.cfg.ID, Name: w.cfg.Name, Description: w.cfg.Description, OS: runtime.GOOS, Arch: runtime.GOARCH, Version: w.version, Slots: w.cfg.Slots, Running: len(w.live), Providers: append([]protocol.Provider{}, w.providers...)}
	info.Draining = w.update != nil || w.restarting
	info.StorageBytes = w.storageBytes
	info.Reason = strings.Trim(strings.Join([]string{w.storageReason, w.queueReason}, "; "), "; ")
	w.mu.Unlock()
	// Do not let an oversized provider catalog disconnect the entire Worker:
	// report it as unavailable while existing work and control delivery continue.
	if e := protocol.ValidateWorkerStatus(info); e != nil {
		info.Providers = nil
		info.Reason = "worker provider status exceeds limits; check provider configuration"
	}
	p := protocol.Poll{Protocol: protocol.Version, Worker: info}
	err := w.db.Update(ctx, func(t *store.Tx) error {
		var e error
		p.Events, e = t.Events("", 0, 30)
		if e == nil {
			size := 0
			for i, ev := range p.Events {
				b, _ := json.Marshal(ev)
				if size+len(b) > 5<<20 {
					p.Events = p.Events[:i]
					break
				}
				size += len(b)
			}
		}
		if e != nil {
			return e
		}
		recs, e := store.List[record](t, "commands")
		if e != nil {
			return e
		}
		for _, r := range recs {
			if r.NeedsAck {
				p.CommandAcks = append(p.CommandAcks, r.Command.ID)
				if len(p.CommandAcks) >= 300 {
					break
				}
			}
		}
		return nil
	})
	return p, err
}
func (w *Worker) accept(ctx context.Context, r protocol.Reply) error {
	// Serialize durable acceptance with workspace cleanup and scheduling.
	w.mu.Lock()
	defer w.mu.Unlock()
	w.serverBackpressure = r.EventStorageBlocked
	limited := false
	err := w.db.Update(ctx, func(t *store.Tx) error {
		if e := t.AckEvents(r.EventAcks); e != nil {
			return e
		}
		for _, id := range r.CommandAcks {
			var rec record
			if e := t.Get("commands", id, &rec); e != nil {
				continue
			}
			rec.NeedsAck = false
			if e := t.Put("commands", id, rec); e != nil {
				return e
			}
		}
		usage, err := queueUsage(t)
		if err != nil {
			return err
		}
		for _, cmd := range r.Commands {
			if cmd.Thread.WorkerID != w.cfg.ID || cmd.ID == "" || cmd.Thread.ID == "" {
				continue
			}
			var existing record
			if e := t.Get("commands", cmd.ID, &existing); e == nil {
				existing.NeedsAck = true
				if e = t.Put("commands", cmd.ID, existing); e != nil {
					return e
				}
				continue
			} else if !errors.Is(e, store.ErrNotFound) {
				return e
			}
			state := "pending"
			var cancelled bool
			if (cmd.Kind == "start" || cmd.Kind == "resume") && t.Get("cancelled", cmd.ExecutionID, &cancelled) == nil && cancelled {
				state = "done"
			}
			next := record{Command: cmd, State: state, NeedsAck: true}
			if state == "done" {
				next.compact()
			} else {
				if !reserveQueue(w.queueLimits, usage, next) {
					// No durable acceptance, no acknowledgement: the central
					// queue retains this command until space is available.
					limited = true
					continue
				}
			}
			if e := t.Put("commands", cmd.ID, next); e != nil {
				return e
			}
		}
		return nil
	})
	if err == nil {
		w.queueReason = ""
		if limited {
			w.queueReason = "worker queue capacity reached; additional commands remain on server"
		}
	}
	return err
}
func (w *Worker) scheduleLoop(ctx context.Context, cancel context.CancelFunc) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	reload := time.NewTicker(time.Second)
	defer reload.Stop()
	home := os.Getenv("STRANDOCK_HOME")
	for {
		select {
		case <-ctx.Done():
			return
		case <-reload.C:
			if w.checkRestart(home) {
				cancel()
				return
			}
		case <-tick.C:
			func() {
				defer func() {
					if recover() != nil {
						w.log.Error("scheduler recovered panic")
					}
				}()
				w.schedule(ctx)
			}()
		}
	}
}
func (w *Worker) schedule(ctx context.Context) {
	var rs []record
	if err := w.db.Update(ctx, func(t *store.Tx) error { var e error; rs, e = store.List[record](t, "commands"); return e }); err != nil {
		w.log.Error("schedule read failed", "error", err)
		return
	}
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].CancelOnly != rs[j].CancelOnly {
			return rs[i].CancelOnly
		}
		if rs[i].Command.Kind == "interrupt" && rs[j].Command.Kind != "interrupt" {
			return true
		}
		if rs[j].Command.Kind == "interrupt" && rs[i].Command.Kind != "interrupt" {
			return false
		}
		return rs[i].Command.CreatedAt.Before(rs[j].Command.CreatedAt)
	})
	// Process controls first, including cancellation of pending start/resume.
	for _, r := range rs {
		if r.State != "pending" || r.Command.Kind == "start" || r.Command.Kind == "resume" {
			continue
		}
		w.mu.Lock()
		id := r.Command.Thread.ID
		if w.controls[id] || (r.Command.Kind == "artifact" && w.serverBackpressure) {
			w.mu.Unlock()
			continue
		}
		claimed, ok := w.claimRecord(ctx, r.Command.ID)
		if !ok {
			w.mu.Unlock()
			continue
		}
		w.controls[id] = true
		w.mu.Unlock()
		w.wg.Add(1)
		go func(cmd protocol.Command) {
			defer w.wg.Done()
			defer func() { w.mu.Lock(); delete(w.controls, cmd.Thread.ID); w.mu.Unlock() }()
			w.handleControl(ctx, cmd)
		}(claimed.Command)
	}
	for _, r := range rs {
		if r.State != "pending" || (r.Command.Kind != "start" && r.Command.Kind != "resume") {
			continue
		}
		w.mu.Lock()
		_, busy := w.live[r.Command.Thread.ID]
		full := len(w.live) >= w.cfg.Slots || w.update != nil || w.restarting || w.serverBackpressure
		if r.CancelOnly {
			// Native cleanup is an emergency control, not a new model job.
			full = len(w.live) >= w.cfg.Slots+protocol.EmergencyCleanupSlots
		}
		if busy || full || w.controls[r.Command.Thread.ID] {
			w.mu.Unlock()
			continue
		}
		claimed, ok := w.claimRecord(ctx, r.Command.ID)
		if !ok {
			w.mu.Unlock()
			continue
		}
		runCtx, cancel := context.WithCancel(ctx)
		x := &running{workerCtx: ctx, cancelOnly: claimed.CancelOnly, cmd: claimed.Command, cancel: cancel}
		w.live[r.Command.Thread.ID] = x
		w.mu.Unlock()
		w.wg.Add(1)
		go func() { defer w.wg.Done(); w.run(runCtx, x) }()
	}
}
func (w *Worker) claimRecord(ctx context.Context, id string) (record, bool) {
	var r record
	ok := false
	err := w.db.Update(ctx, func(t *store.Tx) error {
		if e := t.Get("commands", id, &r); e != nil {
			return e
		}
		if r.State != "pending" {
			return nil
		}
		r.State = "running"
		if r.Command.Thread.Provider == "codex" && !r.Command.Recovery && (r.Command.Kind == "start" || r.Command.Kind == "resume") {
			r.LaunchPending = true
		}
		if e := t.Put("commands", id, r); e != nil {
			return e
		}
		ok = true
		return nil
	})
	return r, err == nil && ok
}
func (w *Worker) done(ctx context.Context, id string) {
	_ = w.db.Update(ctx, func(t *store.Tx) error {
		var r record
		if e := t.Get("commands", id, &r); e != nil {
			return e
		}
		r.compact()
		return t.Put("commands", id, r)
	})
}
func (w *Worker) emit(cmd protocol.Command, kind, turn string, data any) error {
	ev := protocol.NewEvent(w.cfg.ID, cmd.Thread.ID, cmd.ExecutionID, turn, kind, data)
	var question protocol.Question
	if kind == "thread.input_required" || kind == "thread.approval_required" {
		var err error
		question, err = protocol.NormalizeQuestionEvent(&ev)
		if err != nil {
			return err
		}
		kind = ev.Type
	}
	if len(ev.Data) > 3<<20 {
		return errors.New("provider event exceeds safe transport size")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return w.db.Update(ctx, func(t *store.Tx) error {
		if kind == "message.delta" {
			var count int
			_ = t.Get("progress_counts", cmd.ExecutionID, &count)
			if count > 2048 {
				return nil
			}
			if count == 2048 {
				ev = protocol.NewEvent(w.cfg.ID, cmd.Thread.ID, cmd.ExecutionID, turn, "message.progress_truncated", map[string]string{"reason": "progress cap reached; complete messages and result are retained"})
			}
			if e := t.Put("progress_counts", cmd.ExecutionID, count+1); e != nil {
				return e
			}
		}
		if _, e := t.Append(ev); e != nil {
			return e
		}
		var loc localThread
		lookupErr := t.Get("local_threads", cmd.Thread.ID, &loc)
		if question.ID != "" && (lookupErr != nil || loc.Thread.ExecutionID != cmd.ExecutionID) {
			return errors.New("provider question does not belong to the current local execution")
		}
		if lookupErr == nil && loc.Thread.ExecutionID == cmd.ExecutionID {
			var request struct {
				QuestionID string `json:"question_id"`
			}
			if kind == "thread.request_resolved" {
				if err := json.Unmarshal(ev.Data, &request); err != nil {
					return err
				}
			}
			terminal := loc.Thread.State != "" && !protocol.Active(loc.Thread.State) && loc.Thread.State != "queued"
			switch kind {
			case "thread.execution.recovering":
				if terminal {
					break
				}
				loc.Thread.State = "recovering"
			case "thread.execution.started", "turn.started":
				if terminal {
					break
				}
				if kind == "turn.started" {
					// Provider-observed work is also definitive evidence of launch,
					// including a Turn recovered from a legacy journal.
					var rec record
					if err := t.Get("commands", cmd.ID, &rec); err != nil && !errors.Is(err, store.ErrNotFound) {
						return err
					} else if err == nil && rec.LaunchPending {
						rec.LaunchPending = false
						if err := t.Put("commands", cmd.ID, rec); err != nil {
							return err
						}
					}
				}
				loc.Thread.State = "running"
				if turn != "" {
					loc.Thread.TurnID = turn
				}
			case "thread.execution.completed", "thread.execution.interrupted", "thread.execution.failed", "thread.execution.blocked":
				if terminal {
					break
				}
				loc.Thread.State = strings.TrimPrefix(kind, "thread.execution.")
				loc.Thread.Questions = nil
			case "thread.input_required", "thread.approval_required":
				qs, err := protocol.AddPendingQuestion(loc.Thread.Questions, question)
				if err != nil {
					return err
				}
				loc.Thread.Questions = qs
				if kind == "thread.approval_required" {
					loc.Thread.State = "waiting_approval"
				} else {
					loc.Thread.State = "waiting_input"
				}
			case "thread.request_resolved":
				qs := loc.Thread.Questions[:0]
				for _, q := range loc.Thread.Questions {
					if q.ID != request.QuestionID {
						qs = append(qs, q)
					}
				}
				loc.Thread.Questions = qs
				if len(qs) == 0 && (loc.Thread.State == "waiting_input" || loc.Thread.State == "waiting_approval") {
					loc.Thread.State = "running"
				}
			case "thread.background_active":
				loc.Thread.Background = true
			case "thread.background_finished":
				loc.Thread.Background = false
			case "thread.background_unknown":
				loc.Thread.Background = true
			}
			var info struct {
				NativeID string `json:"native_id"`
				Model    string `json:"model"`
				Effort   string `json:"effort"`
			}
			b, _ := json.Marshal(data)
			_ = json.Unmarshal(b, &info)
			if info.NativeID != "" {
				loc.Thread.NativeID = info.NativeID
				loc.Thread.FilesAvailable = true
			}
			if info.Model != "" {
				loc.Thread.Model = info.Model
			}
			if info.Effort != "" {
				loc.Thread.Effort = info.Effort
			}
			loc.Thread.UpdatedAt = time.Now().UTC()
			loc.Thread.ExecutionID = cmd.ExecutionID
			if e := t.Put("local_threads", cmd.Thread.ID, loc); e != nil {
				return e
			}
		}
		return nil
	})
}
func (w *Worker) run(ctx context.Context, x *running) {
	cmd := x.cmd
	defer func() {
		if e := recover(); e != nil && !x.shuttingDown() {
			_ = w.emit(cmd, "thread.execution.failed", "", map[string]string{"reason": "provider worker panic"})
		}
		if x.session != nil {
			_ = x.session.Close()
		}
		x.cancel()
		// A graceful shutdown must leave the same journal that a process
		// crash would leave. Reconcile will preserve a terminal outcome,
		// resume the owned native session, or report uncertainty.
		if !x.shuttingDown() {
			w.done(context.Background(), cmd.ID)
		}
		w.mu.Lock()
		delete(w.live, cmd.Thread.ID)
		w.mu.Unlock()
	}()
	if x.shuttingDown() {
		return
	}
	fail := func(kind, reason string) {
		if x.shuttingDown() {
			return
		}
		if x.cancelOnly {
			_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": reason})
			_ = w.emit(cmd, "thread.background_unknown", "", map[string]string{"reason": "native cancellation could not be verified"})
			kind = "thread.execution.blocked"
		}
		_ = w.emit(cmd, kind, "", map[string]string{"reason": reason})
	}
	if cmd.ExpiresAt != nil && time.Now().After(*cmd.ExpiresAt) {
		fail("thread.execution.failed", "request expired")
		return
	}
	eng := w.engines[cmd.Thread.Provider]
	if eng == nil {
		fail("thread.execution.failed", "provider not installed")
		return
	}
	var loc localThread
	var err error
	if x.cancelOnly {
		err = w.db.Update(ctx, func(t *store.Tx) error { return t.Get("local_threads", cmd.Thread.ID, &loc) })
		if err == nil && (loc.Thread.ExecutionID != cmd.ExecutionID || loc.Thread.NativeID == "" || !loc.Thread.FilesAvailable || !w.ownedRecoveryPath(loc)) {
			err = errors.New("owned native cancellation workspace unavailable")
		}
	} else {
		loc, err = w.space(ctx, cmd)
	}
	if err != nil {
		fail("thread.execution.blocked", err.Error())
		return
	}
	if !cmd.Recovery && len(cmd.Files) > 0 {
		// A matching queued Thread cannot have launched native work yet:
		// the durable starting state is written only after attachment staging.
		replay := cmd.Kind == "start" && loc.Thread.NativeID == "" && loc.Thread.ExecutionID == cmd.ExecutionID && loc.Thread.State == "queued"
		if e := w.stageAttachments(ctx, cmd, replay); e != nil {
			if ctx.Err() != nil && !x.shuttingDown() {
				fail("thread.execution.interrupted", "attachment preparation interrupted")
				return
			}
			fail("thread.execution.blocked", e.Error())
			return
		}
	}
	th := loc.Thread
	th.ExecutionID = cmd.ExecutionID
	if !cmd.Recovery {
		th.TurnID = ""
	}
	th.Questions = nil
	th.Model = cmd.Thread.Model
	th.Effort = cmd.Thread.Effort
	th.CodexPermissions = cmd.Thread.CodexPermissions
	th.Persistent = cmd.Thread.Persistent
	if err = w.db.Update(ctx, func(t *store.Tx) error {
		if cmd.Thread.Provider == "codex" && !cmd.Recovery && loc.Thread.ExecutionID != cmd.ExecutionID {
			var rec record
			if err := t.Get("commands", cmd.ID, &rec); err != nil {
				return err
			}
			rec.PreviousTurnID = loc.Thread.TurnID
			if err := t.Put("commands", cmd.ID, rec); err != nil {
				return err
			}
		}
		loc.Thread = th
		if !x.cancelOnly || protocol.Active(loc.Thread.State) || loc.Thread.State == "queued" {
			loc.Thread.State = "starting"
		}
		return t.Put("local_threads", th.ID, loc)
	}); err != nil {
		fail("thread.execution.blocked", err.Error())
		return
	}
	w.runProvider(ctx, x, eng, provider.Run{Thread: th, Prompt: cmd.Prompt, Dir: loc.Path, Recovery: cmd.Recovery, CancelOnly: x.cancelOnly})
}

func (w *Worker) openProvider(ctx context.Context, cmd protocol.Command, eng provider.Engine) (provider.Session, error) {
	var s provider.Session
	var e error
	for attempt := 0; attempt < 4; attempt++ {
		s, e = eng.Open(ctx)
		if e == nil {
			break
		}
		_ = w.emit(cmd, "thread.execution.recovering", "", map[string]string{"reason": "provider initialization retry"})
		select {
		case <-ctx.Done():
			break
		case <-time.After(time.Duration(1<<attempt) * time.Second):
		}
		if ctx.Err() != nil {
			break
		}
	}
	return s, e
}

func (w *Worker) runProvider(ctx context.Context, x *running, eng provider.Engine, r provider.Run) {
	cmd := x.cmd
	emit := func(kind, turn string, payload any) error {
		if x.shuttingDown() && (kind == "thread.execution.interrupted" || kind == "thread.execution.failed" || kind == "thread.execution.blocked" || kind == "thread.background_unknown") {
			return x.workerCtx.Err()
		}
		return w.emit(cmd, kind, turn, payload)
	}
	const maxRecoveries = 2
	for attempt := 0; ; attempt++ {
		if x.shuttingDown() {
			return
		}
		s, err := w.openProvider(ctx, cmd, eng)
		if err == nil {
			w.mu.Lock()
			x.session = s
			w.mu.Unlock()
			if r.Recovery && r.Thread.NativeID != "" {
				err = w.db.Update(ctx, func(t *store.Tx) error {
					var e error
					r.CancelOnly, r.CancelTurnID, e = readCancellation(t, cmd.ExecutionID)
					return e
				})
			}
			if err == nil {
				run := r
				if cmd.Thread.Provider == "codex" {
					err = w.db.Update(ctx, func(t *store.Tx) error {
						var rec record
						if e := t.Get("commands", cmd.ID, &rec); e != nil {
							return e
						}
						run.LaunchNotAttempted, run.PreviousTurnID = rec.LaunchPending, rec.PreviousTurnID
						return nil
					})
					run.BeforeLaunch = func() error {
						return w.db.Update(ctx, func(t *store.Tx) error {
							cancelled, _, err := readCancellation(t, cmd.ExecutionID)
							if err != nil {
								return err
							}
							if cancelled {
								return context.Canceled
							}
							var rec record
							if err := t.Get("commands", cmd.ID, &rec); err != nil {
								return err
							}
							if rec.State != "running" || rec.Command.ExecutionID != cmd.ExecutionID {
								return errors.New("native launch journal changed")
							}
							if !rec.LaunchPending {
								return nil
							}
							rec.LaunchPending = false
							return t.Put("commands", cmd.ID, rec)
						})
					}
				}
				if run.CancelOnly {
					run.Prompt = ""
					if expected := run.CancelTurnID; expected != "" {
						run.AcceptCancellation = func() error {
							return w.db.Update(ctx, func(t *store.Tx) error { return acceptRecoveredCancellation(t, cmd.ExecutionID, expected) })
						}
						run.RejectCancellation = func() (string, error) {
							if err := w.db.Update(ctx, func(t *store.Tx) error {
								discarded, err := discardConditionalCancellation(t, cmd.ExecutionID, expected)
								if err != nil {
									return err
								}
								if !discarded {
									return provider.ErrTurnChanged
								}
								var rec record
								if err = t.Get("commands", cmd.ID, &rec); err != nil {
									return err
								}
								rec.CancelOnly = false
								if err = t.Put("commands", cmd.ID, rec); err != nil {
									return err
								}
								_, err = t.Append(protocol.NewEvent(w.cfg.ID, cmd.Thread.ID, cmd.ExecutionID, expected, "thread.control_failed", map[string]string{"reason": "turn changed; stale cancellation discarded"}))
								return err
							}); err != nil {
								return "", err
							}
							r.CancelOnly, r.CancelTurnID = false, ""
							return r.Prompt, nil
						}
					}
				}
				if err == nil {
					err = s.Run(ctx, run, emit)
				}
			}
			w.mu.Lock()
			x.session = nil
			w.mu.Unlock()
			_ = s.Close()
			if err == nil {
				return
			}
		}
		if x.shuttingDown() {
			return
		}
		var loc localThread
		var cancelled, rejected, launchPending bool
		var expected string
		stateErr := w.db.Update(context.Background(), func(t *store.Tx) error {
			var e error
			cancelled, expected, e = readCancellation(t, cmd.ExecutionID)
			if e != nil {
				return e
			}
			if r.CancelOnly && r.CancelTurnID != "" && errors.Is(err, provider.ErrTurnChanged) {
				rejected, e = discardConditionalCancellation(t, cmd.ExecutionID, r.CancelTurnID)
				if e != nil {
					return e
				}
				if rejected {
					cancelled, expected = false, ""
					var rec record
					if e = t.Get("commands", cmd.ID, &rec); e != nil {
						return e
					}
					rec.CancelOnly = false
					if e = t.Put("commands", cmd.ID, rec); e != nil {
						return e
					}
				}
			}
			if cmd.Thread.Provider == "codex" {
				var rec record
				if e := t.Get("commands", cmd.ID, &rec); e != nil {
					return e
				}
				launchPending = rec.LaunchPending
			}
			return t.Get("local_threads", cmd.Thread.ID, &loc)
		})
		if x.shuttingDown() {
			return
		}
		if rejected && stateErr == nil {
			_ = emit("thread.control_failed", r.CancelTurnID, map[string]string{"reason": "turn changed; stale cancellation discarded"})
			r.CancelOnly, r.CancelTurnID = false, ""
			if !protocol.Active(loc.Thread.State) {
				return // preserve a previously completed result and its background state
			}
			if r.Prompt == "" {
				_ = emit("thread.execution.blocked", "", map[string]string{"reason": "stale cancellation rejected; original request unavailable for recovery"})
				_ = emit("thread.background_unknown", "", map[string]string{"reason": "native execution requires inspection"})
				return
			}
			// Resume the original native session, not the rejected stop.
			// The provider will observe its existing active Turn.
			err = provider.ErrSessionLost
		}
		canRecover := stateErr == nil && loc.Thread.ExecutionID == cmd.ExecutionID && (loc.Thread.NativeID != "" || launchPending && !cancelled && !r.CancelOnly) && loc.Thread.FilesAvailable && w.ownedRecoveryPath(loc)
		if r.CancelOnly || cancelled && stateErr == nil && loc.Thread.ExecutionID == cmd.ExecutionID && loc.Thread.NativeID != "" {
			if attempt >= maxRecoveries || !canRecover || ctx.Err() != nil || (r.CancelOnly && !errors.Is(err, provider.ErrSessionLost)) {
				_ = emit("thread.control_failed", "", map[string]string{"reason": "native cancellation could not be verified: " + err.Error()})
				_ = emit("thread.background_unknown", "", map[string]string{"reason": "native cancellation could not be verified"})
				_ = emit("thread.execution.blocked", "", map[string]string{"reason": "native cancellation could not be verified"})
				return
			}
			r.CancelOnly = true
			r.CancelTurnID = expected
		} else if stateErr == nil && loc.Thread.ExecutionID == cmd.ExecutionID && !protocol.Active(loc.Thread.State) && loc.Thread.State != "queued" {
			// Do not rewrite a durable outcome when only its provider transport
			// failed; any previously retained service may require inspection.
			if loc.Thread.Background {
				_ = emit("thread.background_unknown", "", map[string]string{"reason": err.Error()})
			}
			return
		}
		if !r.CancelOnly && (ctx.Err() != nil || cancelled || errors.Is(err, context.Canceled)) {
			_ = emit("thread.execution.interrupted", "", map[string]string{"reason": "execution interrupted during provider recovery"})
			if loc.Thread.Background {
				_ = emit("thread.background_unknown", "", map[string]string{"reason": "background termination could not be verified"})
			}
			return
		}
		if attempt >= maxRecoveries || (!r.CancelOnly && !errors.Is(err, provider.ErrSessionLost)) || !canRecover {
			_ = emit("thread.execution.blocked", "", map[string]string{"reason": err.Error()})
			if loc.Thread.Background {
				_ = emit("thread.background_unknown", "", map[string]string{"reason": "background termination could not be verified"})
			}
			return
		}
		// The previous process is gone, so outstanding RPC requests cannot be
		// answered safely. The resumed provider may present new requests.
		for _, q := range loc.Thread.Questions {
			if e := emit("thread.request_resolved", q.TurnID, map[string]string{"question_id": q.ID}); e != nil {
				_ = emit("thread.execution.blocked", "", map[string]string{"reason": e.Error()})
				return
			}
		}
		loc.Thread.Questions = nil
		if e := emit("thread.execution.recovering", "", map[string]string{"reason": "provider process exited; reconciling saved native session"}); e != nil {
			_ = emit("thread.execution.blocked", "", map[string]string{"reason": e.Error()})
			return
		}
		r.Thread = loc.Thread
		r.Recovery = true
		r.Dir = loc.Path
		// Preserve the recovery marker through a subsequent Worker restart.
		if e := w.db.Update(ctx, func(t *store.Tx) error {
			var rec record
			if err := t.Get("commands", cmd.ID, &rec); err != nil {
				return err
			}
			rec.Command.Recovery = true
			rec.CancelOnly = r.CancelOnly
			if r.CancelOnly && r.CancelTurnID == "" {
				rec.Command.Prompt = ""
			}
			rec.Command.Thread = loc.Thread
			rec.Command.Kind = "resume"
			rec.Command.Files = nil
			rec.Command.ExpiresAt = nil
			return t.Put("commands", cmd.ID, rec)
		}); e != nil {
			if !x.shuttingDown() {
				_ = emit("thread.execution.blocked", "", map[string]string{"reason": e.Error()})
			}
			return
		}
		select {
		case <-ctx.Done():
			if x.shuttingDown() {
				return
			}
			if r.CancelOnly {
				_ = emit("thread.background_unknown", "", map[string]string{"reason": "native cancellation could not be verified"})
				_ = emit("thread.execution.blocked", "", map[string]string{"reason": "native cancellation could not be verified"})
				return
			}
			_ = emit("thread.execution.interrupted", "", map[string]string{"reason": "execution interrupted before recovery"})
			if loc.Thread.Background {
				_ = emit("thread.background_unknown", "", map[string]string{"reason": "background termination could not be verified"})
			}
			return
		case <-time.After(time.Duration(1<<attempt) * time.Second):
		}
	}
}

func (w *Worker) ownedRecoveryPath(loc localThread) bool {
	root, err := filepath.EvalSymlinks(w.cfg.WorkspaceRoot)
	if err != nil {
		return false
	}
	real, err := filepath.EvalSymlinks(loc.Path)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(root, real)
	if err != nil || relative != loc.Thread.ID {
		return false
	}
	info, err := os.Stat(real)
	return err == nil && info.IsDir()
}

func (w *Worker) space(ctx context.Context, cmd protocol.Command) (localThread, error) {
	var loc localThread
	if e := w.cleanInactive(ctx, cmd.Thread.ID); e != nil {
		return loc, e
	}
	if err := w.db.Update(ctx, func(t *store.Tx) error {
		e := t.Get("local_threads", cmd.Thread.ID, &loc)
		if e == nil {
			return nil
		}
		if !errors.Is(e, store.ErrNotFound) {
			return e
		}
		if !protocol.ValidThreadID(cmd.Thread.ID) {
			return errors.New("invalid thread id")
		}
		path := filepath.Join(w.cfg.WorkspaceRoot, cmd.Thread.ID)
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		loc = localThread{Thread: cmd.Thread, Path: path}
		loc.Thread.FilesAvailable = true
		return t.Put("local_threads", cmd.Thread.ID, loc)
	}); err != nil {
		return loc, err
	}
	root, e := filepath.EvalSymlinks(w.cfg.WorkspaceRoot)
	if e != nil {
		return loc, e
	}
	real, e := filepath.EvalSymlinks(loc.Path)
	if e != nil && errors.Is(e, os.ErrNotExist) && cmd.Control.AllowMissingFiles {
		if e = os.Mkdir(loc.Path, 0700); e != nil {
			return loc, e
		}
		real, e = filepath.EvalSymlinks(loc.Path)
	}
	if e != nil {
		return loc, errors.New("thread workspace unavailable")
	}
	relative, e := filepath.Rel(root, real)
	if e != nil || relative != cmd.Thread.ID {
		return loc, errors.New("workspace escaped configured root")
	}
	return loc, nil
}
func replayableControl(cmd protocol.Command) bool {
	return cmd.Kind == "artifact" || cmd.Kind == "interrupt" && cmd.Control.Scope == "execution"
}

// queueNativeCancellation keeps a known native session reachable for cleanup
// even when no provider process is currently alive. It never replays a prompt.
func (w *Worker) queueNativeCancellation(ctx context.Context, cmd protocol.Command) (bool, error) {
	queued := false
	err := w.db.Update(ctx, func(t *store.Tx) error {
		if err := validateCancellationTurn(t, cmd); err != nil {
			return err
		}
		var loc localThread
		if e := t.Get("local_threads", cmd.Thread.ID, &loc); errors.Is(e, store.ErrNotFound) {
			return nil
		} else if e != nil {
			return e
		}
		if loc.Thread.ExecutionID != cmd.ExecutionID || loc.Thread.NativeID == "" || (!protocol.Active(loc.Thread.State) && !loc.Thread.Background) {
			return nil
		}
		if !loc.Thread.FilesAvailable || !w.ownedRecoveryPath(loc) {
			return provider.ErrCancellationUnconfirmed
		}
		if err := persistCancellation(t, cmd, true); err != nil {
			return err
		}
		recs, err := store.List[record](t, "commands")
		if err != nil {
			return err
		}
		for _, r := range recs {
			if r.Command.ExecutionID == cmd.ExecutionID && r.State == "pending" && (r.Command.Kind == "start" || r.Command.Kind == "resume") {
				r.CancelOnly = true
				r.Command.Kind, r.Command.Recovery = "resume", true
				r.Command.Thread, r.Command.ExpiresAt, r.Command.Files = loc.Thread, nil, nil
				if cmd.Control.TurnID == "" {
					r.Command.Prompt = ""
				}
				queued = true
				return t.Put("commands", r.Command.ID, r)
			}
		}
		// A previous attempt may have reported an unverified stop. A fresh
		// explicit stop can retry using the preserved native session.
		recovery := protocol.Command{ID: protocol.ID(), Kind: "resume", Recovery: true, Thread: loc.Thread, ExecutionID: cmd.ExecutionID, CreatedAt: time.Now().UTC()}
		next := record{Command: recovery, State: "pending", CancelOnly: true}
		usage, err := queueUsage(t)
		if err != nil {
			return err
		}
		if !reserveQueue(w.queueLimits, usage, next) {
			return errors.New("worker cancellation recovery capacity exhausted")
		}
		queued = true
		return t.Put("commands", recovery.ID, next)
	})
	return queued, err
}

func (w *Worker) handleControl(ctx context.Context, cmd protocol.Command) {
	defer func() {
		if recovered := recover(); recovered != nil {
			kind := "thread.control_failed"
			data := map[string]string{"reason": "control panic"}
			if cmd.Kind == "artifact" {
				kind = "thread.artifact_failed"
				data["id"], data["command_id"] = cmd.Control.RequestID, cmd.ID
			}
			_ = w.emit(cmd, kind, "", data)
		}
		if ctx.Err() == nil || !replayableControl(cmd) {
			w.done(context.Background(), cmd.ID)
		}
	}()
	if ctx.Err() != nil {
		return
	}
	if cmd.Kind == "artifact" {
		w.artifact(ctx, cmd)
		return
	}
	w.mu.Lock()
	live := w.live[cmd.Thread.ID]
	var s provider.Session
	if live != nil {
		s = live.session
	}
	w.mu.Unlock()
	if live == nil && cmd.Kind == "interrupt" {
		if cmd.Control.Scope == "execution" {
			queued, err := w.queueNativeCancellation(ctx, cmd)
			if err != nil {
				_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": err.Error()})
				if !errors.Is(err, provider.ErrTurnChanged) {
					_ = w.emit(cmd, "thread.background_unknown", "", map[string]string{"reason": "native cancellation could not be verified"})
				}
				return
			}
			if queued {
				_ = w.emit(cmd, "thread.control_accepted", "", map[string]string{"kind": cmd.Kind, "reason": "native cancellation recovery queued"})
				return
			}
		}
		var loc localThread
		if w.db.Update(ctx, func(t *store.Tx) error { return t.Get("local_threads", cmd.Thread.ID, &loc) }) == nil &&
			loc.Thread.ExecutionID == cmd.ExecutionID && !protocol.Active(loc.Thread.State) {
			_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": "execution already ended; background status may require local inspection"})
			return
		}
		// Only an unconditioned execution stop can cancel work before
		// its native Turn has started.
		if cmd.Control.Scope != "execution" || cmd.Control.TurnID != "" {
			_ = w.emit(cmd, "thread.control_failed", cmd.Control.TurnID, map[string]string{"reason": "turn changed or no native turn available"})
			return
		}
		// Cancel a queued start/resume, including a delayed duplicate queue delivery.
		if err := w.db.Update(ctx, func(t *store.Tx) error {
			if e := persistCancellation(t, cmd, false); e != nil {
				return e
			}
			rs, e := store.List[record](t, "commands")
			if e != nil {
				return e
			}
			for _, r := range rs {
				if r.Command.ExecutionID == cmd.ExecutionID && r.State == "pending" && (r.Command.Kind == "start" || r.Command.Kind == "resume") {
					r.compact()
					if e = t.Put("commands", r.Command.ID, r); e != nil {
						return e
					}
				}
			}
			return nil
		}); err != nil {
			_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": err.Error()})
			return
		}
		_ = w.emit(cmd, "thread.execution.interrupted", "", map[string]string{"reason": "queued execution interrupted"})
		return
	}
	if live == nil || live.cmd.ExecutionID != cmd.ExecutionID {
		_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": "execution is not active"})
		return
	}
	if s == nil && cmd.Kind == "interrupt" {
		// Synchronize with provider publication. A recovered provider
		// must either see the pending marker before Run or receive the stop
		// through its live acceptance gate, never fall between the two.
		w.mu.Lock()
		if w.live[cmd.Thread.ID] != live {
			w.mu.Unlock()
			_ = w.emit(cmd, "thread.control_failed", cmd.Control.TurnID, map[string]string{"reason": "execution is not active"})
			return
		}
		s = live.session
		if s != nil {
			w.mu.Unlock()
		} else {
			if cmd.Control.Scope != "execution" {
				w.mu.Unlock()
				_ = w.emit(cmd, "thread.control_failed", cmd.Control.TurnID, map[string]string{"reason": "native turn not ready"})
				return
			}
			recovered := live.cmd.Recovery && live.cmd.Thread.NativeID != ""
			if !recovered && cmd.Control.TurnID != "" {
				w.mu.Unlock()
				_ = w.emit(cmd, "thread.control_failed", cmd.Control.TurnID, map[string]string{"reason": provider.ErrTurnChanged.Error()})
				return
			}
			err := w.db.Update(ctx, func(t *store.Tx) error { return persistCancellation(t, cmd, recovered) })
			if err == nil && !recovered {
				live.cancel()
			}
			w.mu.Unlock()
			if err != nil {
				_ = w.emit(cmd, "thread.control_failed", cmd.Control.TurnID, map[string]string{"reason": err.Error()})
				return
			}
			if recovered {
				_ = w.emit(cmd, "thread.control_accepted", "", map[string]string{"kind": cmd.Kind, "reason": "native cancellation recovery pending"})
			}
			return
		}
	}
	if s == nil {
		_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": "provider still starting"})
		return
	}
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var controlErr error
	if cmd.Kind == "interrupt" && cmd.Control.Scope == "execution" {
		// Persist only inside the adapter's validated native execution
		// gate, before any native stop is performed.
		controlErr = s.InterruptExecution(call, cmd, func() error {
			return w.db.Update(call, func(t *store.Tx) error { return persistCancellation(t, cmd, false) })
		})
	} else {
		controlErr = s.Control(call, cmd)
	}
	if controlErr != nil {
		_ = w.emit(cmd, "thread.control_failed", cmd.Control.TurnID, map[string]string{"reason": fmt.Sprint(controlErr)})
		return
	}
	_ = w.emit(cmd, "thread.control_accepted", cmd.Control.TurnID, map[string]string{"kind": cmd.Kind})
}

// Register exchanges a one-time code for a persistent per-worker credential.
func Register(ctx context.Context, cfg config.Worker, code string) (config.Worker, error) {
	if !config.SecureURL(cfg.Server) {
		return cfg, errors.New("HTTPS server required")
	}
	b, _ := json.Marshal(protocol.Registration{Code: code, Name: cfg.Name, Description: cfg.Description})
	req, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(cfg.Server, "/")+"/v1/register", strings.NewReader(string(b)))
	if e != nil {
		return cfg, e
	}
	req.Header.Set("Content-Type", "application/json")
	cl := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := cl.Do(req)
	if e != nil {
		return cfg, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return cfg, fmt.Errorf("registration HTTP %d", resp.StatusCode)
	}
	var cred protocol.Credentials
	if e = json.NewDecoder(resp.Body).Decode(&cred); e != nil {
		return cfg, e
	}
	cfg.ID = cred.ID
	cfg.Token = cred.Token
	return cfg, cfg.Validate()
}

func (w *Worker) checkUpdate(ctx context.Context, r *protocol.Release) error {
	if !w.cfg.AutoUpdate || w.cfg.ReleasePublicKey == "" || r == nil || !release.Newer(r.Version, w.version) {
		return nil
	}
	if home := os.Getenv("STRANDOCK_HOME"); home != "" {
		if b, e := os.ReadFile(filepath.Join(home, "update-retry-after")); e == nil {
			if until, e := time.Parse(time.RFC3339, string(b)); e == nil && time.Now().Before(until) {
				return nil
			}
		}
	}
	w.mu.Lock()
	if until := w.updateFailed[r.Version]; time.Now().Before(until) {
		w.mu.Unlock()
		return nil
	}
	if w.update == nil {
		if e := release.Verify(*r, w.cfg.ReleasePublicKey); e != nil {
			w.updateFailed[r.Version] = time.Now().Add(10 * time.Minute)
			w.mu.Unlock()
			_ = w.db.Update(ctx, func(t *store.Tx) error {
				_, err := t.Append(protocol.NewEvent(w.cfg.ID, "", "", "", "worker.update_failed", map[string]string{"reason": e.Error(), "version": r.Version}))
				return err
			})
			return nil
		}
		w.update = r
	}
	active := len(w.live) + len(w.controls)
	candidate := w.update
	w.mu.Unlock()
	if active > 0 {
		return nil
	}
	dir, e := config.Dir()
	if e != nil {
		return e
	} // explicit worker home is passed to supervisor via environment
	if home := os.Getenv("STRANDOCK_HOME"); home != "" {
		dir = home
	}
	stage, e := release.StageWorker(ctx, *candidate, w.cfg.ReleasePublicKey, filepath.Join(dir, "updates"), w.cfg.Server, w.cfg.ID, w.cfg.Token)
	if e != nil {
		w.log.Error("worker update rejected", "error", e)
		w.mu.Lock()
		w.updateFailed[candidate.Version] = time.Now().Add(10 * time.Minute)
		w.update = nil
		w.mu.Unlock()
		_ = w.db.Update(ctx, func(t *store.Tx) error {
			_, err := t.Append(protocol.NewEvent(w.cfg.ID, "", "", "", "worker.update_failed", map[string]string{"reason": e.Error(), "version": candidate.Version}))
			return err
		})
		return nil
	}
	b, _ := json.Marshal(struct {
		Path    string           `json:"path"`
		Release protocol.Release `json:"release"`
	}{stage, *candidate})
	if e = os.WriteFile(filepath.Join(dir, "update-candidate.json"), b, 0600); e != nil {
		os.Remove(stage)
		w.mu.Lock()
		w.update = nil
		w.mu.Unlock()
		return nil
	}
	return ErrUpdateReady
}
