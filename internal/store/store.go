// Package store implements a small transactional SQLite document store and ordered event journal.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

// SQLite's built-in lower() folds ASCII only. Keep the existing Unicode
// case-insensitive search behavior without decoding every Thread in Go.
var searchFunctionErr = sqlite.RegisterDeterministicScalarFunction("strandock_lower", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	if s, ok := args[0].(string); ok {
		return strings.ToLower(s), nil
	}
	return nil, nil
})

type DB struct {
	db   *sql.DB
	path string
}
type Tx struct{ tx *sql.Tx }

func Open(path string) (*DB, error) {
	if searchFunctionErr != nil {
		return nil, searchFunctionErr
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA synchronous=FULL;
 CREATE TABLE IF NOT EXISTS objects(kind TEXT NOT NULL,id TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id));
 CREATE TABLE IF NOT EXISTS events(cursor INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT NOT NULL UNIQUE,thread_id TEXT NOT NULL,data BLOB NOT NULL);
 CREATE INDEX IF NOT EXISTS command_worker ON objects(kind,json_extract(CAST(data AS TEXT),'$.thread.worker_id'));
 CREATE INDEX IF NOT EXISTS command_budget ON objects(kind,json_extract(CAST(data AS TEXT),'$.delivered'),json_extract(CAST(data AS TEXT),'$.kind'),json_extract(CAST(data AS TEXT),'$.thread.worker_id'),length(data));
 CREATE INDEX IF NOT EXISTS materialized_worker ON objects(kind,json_extract(CAST(data AS TEXT),'$.worker_id'));
 CREATE INDEX IF NOT EXISTS delivery_worker ON objects(kind,json_extract(CAST(data AS TEXT),'$.event.worker_id'));
 CREATE INDEX IF NOT EXISTS delivery_execution ON objects(kind,json_extract(CAST(data AS TEXT),'$.event.execution_id'),id);
 CREATE INDEX IF NOT EXISTS delivery_due ON objects(kind,json_extract(CAST(data AS TEXT),'$.delivered'),julianday(json_extract(CAST(data AS TEXT),'$.next')));
 CREATE INDEX IF NOT EXISTS owned_object ON objects(kind,json_extract(CAST(data AS TEXT),'$.WorkerID'),json_extract(CAST(data AS TEXT),'$.Kind'));
 CREATE INDEX IF NOT EXISTS local_command_thread ON objects(kind,json_extract(CAST(data AS TEXT),'$.Command.thread.id'),json_extract(CAST(data AS TEXT),'$.State'));
 CREATE INDEX IF NOT EXISTS local_command_state ON objects(kind,json_extract(CAST(data AS TEXT),'$.State'));
 CREATE INDEX IF NOT EXISTS event_thread_cursor ON events(thread_id,cursor);
 CREATE INDEX IF NOT EXISTS event_worker_kind ON events(json_extract(CAST(data AS TEXT),'$.worker_id'),json_extract(CAST(data AS TEXT),'$.type'),cursor);`); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0600)
	return &DB{db: db, path: path}, nil
}
func (d *DB) Directory() string { return filepath.Dir(d.path) }
func (d *DB) Close() error      { return d.db.Close() }
func (d *DB) Update(ctx context.Context, f func(*Tx) error) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(&Tx{tx}); err != nil {
		return err
	}
	return tx.Commit()
}
func (t *Tx) Get(kind, id string, v any) error {
	var b []byte
	err := t.tx.QueryRow("SELECT data FROM objects WHERE kind=? AND id=?", kind, id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
func (t *Tx) Put(kind, id string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = t.tx.Exec("INSERT INTO objects(kind,id,data) VALUES(?,?,?) ON CONFLICT(kind,id) DO UPDATE SET data=excluded.data", kind, id, b)
	return err
}
func (t *Tx) Delete(kind, id string) error {
	_, err := t.tx.Exec("DELETE FROM objects WHERE kind=? AND id=?", kind, id)
	return err
}
func List[T any](t *Tx, kind string) ([]T, error) {
	rows, err := t.tx.Query("SELECT data FROM objects WHERE kind=? ORDER BY id", kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collect[T](rows)
}

// ThreadPage filters and limits results before materializing JSON payloads.
func (t *Tx) ThreadPage(worker, status, query, after string, limit int) ([]protocol.Thread, error) {
	where := "SELECT data FROM objects WHERE kind='threads' AND id>?"
	args := []any{after}
	if worker != "" {
		where += " AND json_extract(CAST(data AS TEXT),'$.worker_id')=?"
		args = append(args, worker)
	}
	if status != "" {
		where += " AND json_extract(CAST(data AS TEXT),'$.state')=?"
		args = append(args, status)
	}
	if query != "" {
		where += " AND instr(strandock_lower(json_extract(CAST(data AS TEXT),'$.title')),?)>0"
		args = append(args, query)
	}
	args = append(args, limit)
	rows, err := t.tx.Query(where+" ORDER BY id LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collect[protocol.Thread](rows)
}

// DeliverySummaries projects out the potentially large webhook event payload.
func DeliverySummaries[T any](t *Tx, execution, after string, limit int) ([]T, error) {
	rows, err := t.tx.Query(`SELECT json_remove(CAST(data AS TEXT),'$.event') FROM objects
	 WHERE kind='outbox' AND json_extract(CAST(data AS TEXT),'$.event.execution_id')=? AND id>? ORDER BY id LIMIT ?`, execution, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collect[T](rows)
}

// DeliveryCounts returns a small notification summary without decoding
// or returning individual webhook attempts or event payloads.
func (t *Tx) DeliveryCounts(execution string) (delivered, pending, retrying int, err error) {
	err = t.tx.QueryRow(`SELECT
        count(CASE WHEN json_extract(CAST(data AS TEXT),'$.delivered')=1 THEN 1 END),
        count(CASE WHEN json_extract(CAST(data AS TEXT),'$.delivered')=0 THEN 1 END),
        count(CASE WHEN json_extract(CAST(data AS TEXT),'$.delivered')=0 AND json_extract(CAST(data AS TEXT),'$.attempts')>0 THEN 1 END)
        FROM objects WHERE kind='outbox' AND json_extract(CAST(data AS TEXT),'$.event.execution_id')=?`, execution).Scan(&delivered, &pending, &retrying)
	return
}

// DueDeliveries reads only the next bounded notification batch.
func DueDeliveries[T any](t *Tx, now time.Time, limit int) ([]T, error) {
	rows, err := t.tx.Query(`SELECT data FROM objects
	 WHERE kind='outbox' AND json_extract(CAST(data AS TEXT),'$.delivered')=0
	 AND julianday(json_extract(CAST(data AS TEXT),'$.next'))<=julianday(?)
	 ORDER BY julianday(json_extract(CAST(data AS TEXT),'$.next')),id LIMIT ?`, now.UTC().Format(time.RFC3339Nano), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collect[T](rows)
}

func collect[T any](rows *sql.Rows) ([]T, error) {
	out := make([]T, 0)
	for rows.Next() {
		var b []byte
		var v T
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (t *Tx) Append(e protocol.Event) (bool, error) {
	b, err := json.Marshal(e)
	if err != nil {
		return false, err
	}
	res, err := t.tx.Exec("INSERT OR IGNORE INTO events(id,thread_id,data) VALUES(?,?,?)", e.ID, e.ThreadID, b)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
func (t *Tx) Events(thread string, after int64, limit int) ([]protocol.Event, error) {
	return t.ExecutionEvents(thread, "", after, limit)
}

// LatestCompletedMessage finds user-facing progress without reading the
// streaming delta history or unrelated artifact payloads.
func (t *Tx) LatestCompletedMessage(thread, execution string) (protocol.Event, error) {
	var e protocol.Event
	var data []byte
	var cursor int64
	err := t.tx.QueryRow(`SELECT cursor,data FROM events WHERE thread_id=?
        AND json_extract(CAST(data AS TEXT),'$.execution_id')=?
        AND json_extract(CAST(data AS TEXT),'$.type')='message.completed'
        ORDER BY cursor DESC LIMIT 1`, thread, execution).Scan(&cursor, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	if err != nil {
		return e, err
	}
	err = json.Unmarshal(data, &e)
	e.Cursor = cursor
	return e, err
}
func (t *Tx) ExecutionEvents(thread, execution string, after int64, limit int) ([]protocol.Event, error) {
	if limit < 1 || limit > 500 {
		limit = 100
	}
	rows, err := t.tx.Query("SELECT cursor,data FROM events WHERE cursor>? AND (?='' OR thread_id=?) AND (?='' OR json_extract(CAST(data AS TEXT),'$.execution_id')=?) ORDER BY cursor LIMIT ?", after, thread, thread, execution, execution, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out = []protocol.Event{}
	// An event page is bounded by both count and payload bytes. The caller
	// continues from the last returned cursor; no event is discarded.
	const pageBytes = 8 << 20
	used := 0
	for rows.Next() {
		var b []byte
		var n int64
		var e protocol.Event
		if err = rows.Scan(&n, &b); err != nil {
			return nil, err
		}
		if len(out) > 0 && len(b) > pageBytes-used {
			break
		}
		used += len(b)
		if err = json.Unmarshal(b, &e); err != nil {
			return nil, err
		}
		e.Cursor = n
		out = append(out, e)
	}
	return out, rows.Err()
}
func (t *Tx) AckEvents(ids []string) error {
	for _, id := range ids {
		if _, err := t.tx.Exec("DELETE FROM events WHERE id=?", id); err != nil {
			return fmt.Errorf("ack event %s: %w", id, err)
		}
	}
	return nil
}

// EventUsage accounts for retained event payloads independently for each worker.
func (t *Tx) EventUsage(worker string) (count int, bytes int64, err error) {
	err = t.tx.QueryRow("SELECT count(*),coalesce(sum(length(data)),0) FROM events WHERE json_extract(CAST(data AS TEXT),'$.worker_id')=?", worker).Scan(&count, &bytes)
	return
}

// Artifact reservations survive command acknowledgement: only a durable
// response or request expiry releases the reserved capacity.
func (t *Tx) ArtifactStorageUsage(worker string) (pending int, used int64, err error) {
	err = t.tx.QueryRow(`SELECT count(*) FROM objects r
		WHERE r.kind='artifact_requests' AND json_extract(CAST(r.data AS TEXT),'$.WorkerID')=?
		AND NOT EXISTS (SELECT 1 FROM objects a WHERE a.kind='artifacts' AND a.id=r.id)`, worker).Scan(&pending)
	if err != nil {
		return
	}
	err = t.tx.QueryRow(`SELECT coalesce(sum(bytes),0) FROM (
		SELECT length(data) AS bytes FROM events WHERE json_extract(CAST(data AS TEXT),'$.worker_id')=?
		AND json_extract(CAST(data AS TEXT),'$.type') IN ('thread.artifact_ready','thread.artifact_failed')
		UNION ALL SELECT length(data) FROM objects WHERE kind='artifacts'
		AND json_extract(CAST(data AS TEXT),'$.worker_id')=?)`, worker, worker).Scan(&used)
	return
}

func (t *Tx) HasArtifactResponse(thread, command string) (bool, error) {
	var exists bool
	err := t.tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM events WHERE thread_id=?
		AND json_extract(CAST(data AS TEXT),'$.type') IN ('thread.artifact_ready','thread.artifact_failed')
		AND json_extract(CAST(data AS TEXT),'$.data.command_id')=?)`, thread, command).Scan(&exists)
	return exists, err
}

func (t *Tx) DeleteArtifactEvents(worker, request string) error {
	_, err := t.tx.Exec(`DELETE FROM events WHERE json_extract(CAST(data AS TEXT),'$.worker_id')=?
		AND json_extract(CAST(data AS TEXT),'$.type') IN ('thread.artifact_ready','thread.artifact_failed')
		AND json_extract(CAST(data AS TEXT),'$.data.id')=?`, worker, request)
	return err
}

func (t *Tx) EventExists(id string) (bool, error) {
	var one int
	err := t.tx.QueryRow("SELECT 1 FROM events WHERE id=?", id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
func (t *Tx) TrimProgress(worker string, limit int) (int64, error) {
	result, err := t.tx.Exec("DELETE FROM events WHERE cursor IN (SELECT cursor FROM events WHERE json_extract(CAST(data AS TEXT),'$.worker_id')=? AND json_extract(CAST(data AS TEXT),'$.type')='message.delta' ORDER BY cursor LIMIT ?)", worker, limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// Pending commands are small per-worker queues, not historical command scans.
func (t *Tx) PendingCommands(worker string) ([]protocol.Command, error) {
	rows, err := t.tx.Query("SELECT data FROM objects WHERE kind='commands' AND json_extract(CAST(data AS TEXT),'$.thread.worker_id')=? AND json_extract(CAST(data AS TEXT),'$.delivered')=0", worker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collect[protocol.Command](rows)
}
func (t *Tx) PendingCommandCount(worker string) (int, error) {
	var n int
	err := t.tx.QueryRow("SELECT count(*) FROM objects WHERE kind='commands' AND json_extract(CAST(data AS TEXT),'$.thread.worker_id')=? AND json_extract(CAST(data AS TEXT),'$.delivered')=0", worker).Scan(&n)
	return n, err
}

// PendingCommandBytes charges serialized commands in independent control lanes.
// An empty worker selects the server-wide usage for the same lane.
func (t *Tx) PendingCommandBytes(worker, lane string) (int64, error) {
	q := "SELECT coalesce(sum(length(data)),0) FROM objects WHERE kind='commands' AND json_extract(CAST(data AS TEXT),'$.delivered')=0"
	var args []any
	if worker != "" {
		q += " AND json_extract(CAST(data AS TEXT),'$.thread.worker_id')=?"
		args = append(args, worker)
	}
	switch lane {
	case "interrupt":
		q += " AND json_extract(CAST(data AS TEXT),'$.kind')='interrupt'"
	case "input":
		q += " AND json_extract(CAST(data AS TEXT),'$.kind') IN ('answer','approve')"
	default:
		q += " AND json_extract(CAST(data AS TEXT),'$.kind') NOT IN ('interrupt','answer','approve')"
	}
	var n int64
	err := t.tx.QueryRow(q, args...).Scan(&n)
	return n, err
}

func (t *Tx) PendingRegularCommandCount(worker string) (int, error) {
	var n int
	err := t.tx.QueryRow("SELECT count(*) FROM objects WHERE kind='commands' AND json_extract(CAST(data AS TEXT),'$.thread.worker_id')=? AND json_extract(CAST(data AS TEXT),'$.delivered')=0 AND json_extract(CAST(data AS TEXT),'$.kind') NOT IN ('interrupt','answer','approve')", worker).Scan(&n)
	return n, err
}

// Emergency controls have a separate bounded queue and retention budget.
func (t *Tx) PendingInterrupts(worker string) ([]protocol.Command, error) {
	rows, err := t.tx.Query("SELECT data FROM objects WHERE kind='commands' AND json_extract(CAST(data AS TEXT),'$.thread.worker_id')=? AND json_extract(CAST(data AS TEXT),'$.delivered')=0 AND json_extract(CAST(data AS TEXT),'$.kind')='interrupt'", worker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collect[protocol.Command](rows)
}

func (t *Tx) PendingInputCommandCount(worker string) (int, error) {
	var n int
	err := t.tx.QueryRow("SELECT count(*) FROM objects WHERE kind='commands' AND json_extract(CAST(data AS TEXT),'$.thread.worker_id')=? AND json_extract(CAST(data AS TEXT),'$.delivered')=0 AND json_extract(CAST(data AS TEXT),'$.kind') IN ('answer','approve')", worker).Scan(&n)
	return n, err
}
func (t *Tx) RetainedInputControlCount(worker string) (int, error) {
	var n int
	err := t.tx.QueryRow("SELECT count(*) FROM objects WHERE kind='control_requests' AND json_extract(CAST(data AS TEXT),'$.WorkerID')=? AND json_extract(CAST(data AS TEXT),'$.Kind') IN ('answer','approve')", worker).Scan(&n)
	return n, err
}
func (t *Tx) RetainedControlCount(worker string, interrupt bool) (int, error) {
	var n int
	err := t.tx.QueryRow("SELECT count(*) FROM objects WHERE kind='control_requests' AND json_extract(CAST(data AS TEXT),'$.WorkerID')=? AND json_extract(CAST(data AS TEXT),'$.Kind') NOT IN ('answer','approve') AND (json_extract(CAST(data AS TEXT),'$.Kind')='interrupt')=?", worker, interrupt).Scan(&n)
	return n, err
}

// LocalCommandUsage accounts for pending/running worker journal entries, not
// already-completed tombstones. Separate control lanes preserve interruption.
type LocalCommandUsage struct {
	Kind  string
	Count int
	Bytes int64
}

func (t *Tx) LocalCommandUsage() ([]LocalCommandUsage, error) {
	rows, err := t.tx.Query(`SELECT CASE WHEN json_extract(CAST(data AS TEXT),'$.CancelOnly')=1 THEN 'interrupt' ELSE json_extract(CAST(data AS TEXT),'$.Command.kind') END,count(*),coalesce(sum(length(data)),0)
	 FROM objects WHERE kind='commands' AND json_extract(CAST(data AS TEXT),'$.State') IN ('pending','running') GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var usage []LocalCommandUsage
	for rows.Next() {
		var entry LocalCommandUsage
		if err = rows.Scan(&entry.Kind, &entry.Count, &entry.Bytes); err != nil {
			return nil, err
		}
		usage = append(usage, entry)
	}
	return usage, rows.Err()
}

// WorkspaceWorkPending checks accepted commands, even before slot acquisition.
func (t *Tx) WorkspaceWorkPending(thread string) (bool, error) {
	var protected bool
	err := t.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM events WHERE thread_id=?)
		OR EXISTS(SELECT 1 FROM objects WHERE kind='commands'
		 AND json_extract(CAST(data AS TEXT),'$.Command.thread.id')=?
		 AND json_extract(CAST(data AS TEXT),'$.State') IN ('pending','running')
		 AND json_extract(CAST(data AS TEXT),'$.Command.kind') IN ('start','resume','artifact'))`, thread, thread).Scan(&protected)
	return protected, err
}

func (t *Tx) OwnedObjectCount(kind, worker string) (int, error) {
	var n int
	err := t.tx.QueryRow("SELECT count(*) FROM objects WHERE kind=? AND json_extract(CAST(data AS TEXT),'$.WorkerID')=?", kind, worker).Scan(&n)
	return n, err
}
func ExpiredObjects[T any](t *Tx, kind string, cutoff time.Time) ([]T, error) {
	rows, err := t.tx.Query("SELECT data FROM objects WHERE kind=? AND julianday(json_extract(CAST(data AS TEXT),'$.CreatedAt'))<=julianday(?)", kind, cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collect[T](rows)
}

// WorkerMaterializedUsage includes the derived copies that otherwise bypass the
// event journal's byte quota: thread state (including pending questions), result
// state, retrieved artifacts, and durable notification outbox.
func (t *Tx) WorkerMaterializedUsage(worker string) (int64, error) {
	var bytes int64
	err := t.tx.QueryRow(`SELECT coalesce(sum(length(data)),0) FROM objects
      WHERE (kind IN ('threads','executions','artifacts') AND json_extract(CAST(data AS TEXT),'$.worker_id')=?)
      OR (kind='outbox' AND json_extract(CAST(data AS TEXT),'$.event.worker_id')=?)`, worker, worker).Scan(&bytes)
	return bytes, err
}
