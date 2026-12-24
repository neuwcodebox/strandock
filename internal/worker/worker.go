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
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/store"
)

type record struct {
	Command  protocol.Command
	State    string
	NeedsAck bool
}
type localThread struct {
	Thread protocol.Thread
	Path   string
	Pinned bool
}
type running struct {
	session provider.Session
	cancel  context.CancelFunc
	cmd     protocol.Command
}
type Worker struct {
	cfg       config.Worker
	db        *store.DB
	engines   map[string]provider.Engine
	log       *slog.Logger
	version   string
	mu        sync.Mutex
	live      map[string]*running
	providers []protocol.Provider
}

func New(cfg config.Worker, db *store.DB, engines map[string]provider.Engine, version string, l *slog.Logger) *Worker {
	return &Worker{cfg: cfg, db: db, engines: engines, version: version, log: l, live: map[string]*running{}}
}
func (w *Worker) Run(ctx context.Context) error {
	if e := os.MkdirAll(w.cfg.WorkspaceRoot, 0700); e != nil {
		return e
	}
	// Recover interrupted journal records without replaying uncertain side effects.
	if err := w.reconcile(ctx); err != nil {
		return err
	}
	go w.probeLoop(ctx)
	go w.scheduleLoop(ctx)
	var delay = time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := w.connect(ctx)
		if ctx.Err() != nil {
			break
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
	// Explicit worker shutdown cancels local provider sessions; disconnect never cancels them.
	w.mu.Lock()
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
			if e = t.Put("commands", r.Command.ID, r); e != nil {
				return e
			}
			if r.Command.Kind == "start" || r.Command.Kind == "resume" {
				ev := protocol.NewEvent(w.cfg.ID, r.Command.Thread.ID, r.Command.ExecutionID, "", "thread.execution.blocked", map[string]string{"reason": "worker restarted during provider execution; prior side effects not safely replayable; resume same thread after review"})
				if _, e = t.Append(ev); e != nil {
					return e
				}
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
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
func (w *Worker) poll(ctx context.Context) (protocol.Poll, error) {
	w.mu.Lock()
	info := protocol.Worker{ID: w.cfg.ID, Name: w.cfg.Name, Description: w.cfg.Description, OS: runtime.GOOS, Arch: runtime.GOARCH, Version: w.version, Slots: w.cfg.Slots, Running: len(w.live), Providers: append([]protocol.Provider{}, w.providers...)}
	w.mu.Unlock()
	p := protocol.Poll{Protocol: protocol.Version, Worker: info}
	err := w.db.Update(ctx, func(t *store.Tx) error {
		var e error
		p.Events, e = t.Events("", 0, 30)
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
	return w.db.Update(ctx, func(t *store.Tx) error {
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
			if e := t.Put("commands", cmd.ID, record{Command: cmd, State: state, NeedsAck: true}); e != nil {
				return e
			}
		}
		return nil
	})
}
func (w *Worker) scheduleLoop(ctx context.Context) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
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
	// Process controls first, including cancellation of pending start/resume.
	for _, r := range rs {
		if r.State != "pending" || r.Command.Kind == "start" || r.Command.Kind == "resume" {
			continue
		}
		if !w.claim(ctx, r.Command.ID) {
			continue
		}
		w.handleControl(ctx, r.Command)
	}
	for _, r := range rs {
		if r.State != "pending" || (r.Command.Kind != "start" && r.Command.Kind != "resume") {
			continue
		}
		w.mu.Lock()
		_, busy := w.live[r.Command.Thread.ID]
		full := len(w.live) >= w.cfg.Slots
		if busy || full {
			w.mu.Unlock()
			continue
		}
		if !w.claim(ctx, r.Command.ID) {
			w.mu.Unlock()
			continue
		}
		runCtx, cancel := context.WithCancel(ctx)
		x := &running{cmd: r.Command, cancel: cancel}
		w.live[r.Command.Thread.ID] = x
		w.mu.Unlock()
		go w.run(runCtx, x)
	}
}
func (w *Worker) claim(ctx context.Context, id string) bool {
	ok := false
	err := w.db.Update(ctx, func(t *store.Tx) error {
		var r record
		if e := t.Get("commands", id, &r); e != nil {
			return e
		}
		if r.State != "pending" {
			return nil
		}
		r.State = "running"
		if e := t.Put("commands", id, r); e != nil {
			return e
		}
		ok = true
		return nil
	})
	return err == nil && ok
}
func (w *Worker) done(ctx context.Context, id string) {
	_ = w.db.Update(ctx, func(t *store.Tx) error {
		var r record
		if e := t.Get("commands", id, &r); e != nil {
			return e
		}
		r.State = "done"
		return t.Put("commands", id, r)
	})
}
func (w *Worker) emit(cmd protocol.Command, kind, turn string, data any) error {
	ev := protocol.NewEvent(w.cfg.ID, cmd.Thread.ID, cmd.ExecutionID, turn, kind, data)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return w.db.Update(ctx, func(t *store.Tx) error {
		if _, e := t.Append(ev); e != nil {
			return e
		}
		var loc localThread
		if t.Get("local_threads", cmd.Thread.ID, &loc) == nil {
			switch kind {
			case "thread.execution.started", "turn.started":
				loc.Thread.State = "running"
				if turn != "" {
					loc.Thread.TurnID = turn
				}
			case "thread.execution.completed", "thread.execution.interrupted", "thread.execution.failed", "thread.execution.blocked":
				loc.Thread.State = strings.TrimPrefix(kind, "thread.execution.")
			case "thread.input_required":
				loc.Thread.State = "waiting_input"
			case "thread.approval_required":
				loc.Thread.State = "waiting_approval"
			case "thread.background_active":
				loc.Thread.Background = true
			case "thread.background_finished":
				loc.Thread.Background = false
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
		if e := recover(); e != nil {
			_ = w.emit(cmd, "thread.execution.failed", "", map[string]string{"reason": "provider worker panic"})
		}
		if x.session != nil {
			_ = x.session.Close()
		}
		x.cancel()
		w.done(context.Background(), cmd.ID)
		w.mu.Lock()
		delete(w.live, cmd.Thread.ID)
		w.mu.Unlock()
	}()
	if cmd.ExpiresAt != nil && time.Now().After(*cmd.ExpiresAt) {
		_ = w.emit(cmd, "thread.execution.failed", "", map[string]string{"reason": "request expired"})
		return
	}
	eng := w.engines[cmd.Thread.Provider]
	if eng == nil {
		_ = w.emit(cmd, "thread.execution.failed", "", map[string]string{"reason": "provider not installed"})
		return
	}
	loc, err := w.space(ctx, cmd)
	if err != nil {
		_ = w.emit(cmd, "thread.execution.blocked", "", map[string]string{"reason": err.Error()})
		return
	}
	th := loc.Thread
	th.ExecutionID = cmd.ExecutionID
	th.Model = cmd.Thread.Model
	th.Effort = cmd.Thread.Effort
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
	if e != nil {
		_ = w.emit(cmd, "thread.execution.blocked", "", map[string]string{"reason": e.Error()})
		return
	}
	w.mu.Lock()
	x.session = s
	w.mu.Unlock()
	if e = s.Run(ctx, provider.Run{Thread: th, Prompt: cmd.Prompt, Dir: loc.Path}, func(k, t string, v any) error { return w.emit(cmd, k, t, v) }); e != nil {
		typ := "thread.execution.blocked"
		if errors.Is(e, context.Canceled) {
			typ = "thread.execution.interrupted"
		}
		_ = w.emit(cmd, typ, "", map[string]string{"reason": e.Error()})
	}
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
		if len(cmd.Thread.ID) != 32 || strings.ContainsAny(cmd.Thread.ID, "/\\.") {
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
	if e != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return loc, errors.New("workspace escaped configured root")
	}
	return loc, nil
}
func (w *Worker) handleControl(ctx context.Context, cmd protocol.Command) {
	defer w.done(context.Background(), cmd.ID)
	defer func() {
		if recover() != nil {
			_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": "control panic"})
		}
	}()
	w.mu.Lock()
	live := w.live[cmd.Thread.ID]
	var s provider.Session
	if live != nil {
		s = live.session
	}
	w.mu.Unlock()
	if live == nil && cmd.Kind == "interrupt" {
		// Cancel a queued start/resume, including a delayed duplicate queue delivery.
		_ = w.db.Update(ctx, func(t *store.Tx) error {
			if e := t.Put("cancelled", cmd.ExecutionID, true); e != nil {
				return e
			}
			rs, e := store.List[record](t, "commands")
			if e != nil {
				return e
			}
			for _, r := range rs {
				if r.Command.ExecutionID == cmd.ExecutionID && r.State == "pending" && (r.Command.Kind == "start" || r.Command.Kind == "resume") {
					r.State = "done"
					if e = t.Put("commands", r.Command.ID, r); e != nil {
						return e
					}
				}
			}
			return nil
		})
		_ = w.emit(cmd, "thread.execution.interrupted", "", map[string]string{"reason": "queued execution interrupted"})
		return
	}
	if live == nil || live.cmd.ExecutionID != cmd.ExecutionID {
		_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": "execution is not active"})
		return
	}
	if s == nil && cmd.Kind == "interrupt" {
		live.cancel()
		return
	}
	if s == nil {
		_ = w.emit(cmd, "thread.control_failed", "", map[string]string{"reason": "provider still starting"})
		return
	}
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if e := s.Control(call, cmd); e != nil {
		_ = w.emit(cmd, "thread.control_failed", cmd.Control.TurnID, map[string]string{"reason": fmt.Sprint(e)})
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
