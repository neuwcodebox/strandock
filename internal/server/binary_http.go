package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

const transferIdle = 2 * time.Minute

// Transfer bodies use their own concurrency lane and an inactivity deadline,
// not the ordinary finite JSON request/response size and time budgets.
type transferReader struct {
	controller *http.ResponseController
	r          io.Reader
}

func (r transferReader) Read(p []byte) (int, error) {
	if err := r.controller.SetReadDeadline(time.Now().Add(transferIdle)); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type transferWriter struct {
	http.ResponseWriter
}

func (w transferWriter) Write(p []byte) (int, error) {
	if err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(transferIdle)); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(p)
}

func binaryRoute(r *http.Request) bool {
	p := r.URL.Path
	return strings.HasPrefix(p, "/v1/uploads/") ||
		strings.HasPrefix(p, "/v1/worker/uploads/") ||
		strings.HasPrefix(p, "/v1/worker/artifacts/") ||
		strings.HasPrefix(p, "/v1/artifacts/") && strings.HasSuffix(p, "/content") ||
		strings.HasPrefix(p, "/download/") && r.URL.Query().Get("file") == "1"
}

func (h *HTTP) transferResponse(w http.ResponseWriter, r *http.Request, next http.Handler) {
	select {
	case h.transferSlots <- struct{}{}:
		defer func() { <-h.transferSlots }()
	default:
		jsonOut(w, http.StatusTooManyRequests, Problem{"rate_limit", "binary transfer capacity exhausted"})
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(transferIdle)); err != nil {
		reply(w, nil, problem("unavailable", "binary response deadline unavailable"))
		return
	}
	next.ServeHTTP(w, r)
}

func (h *HTTP) putUpload(w http.ResponseWriter, r *http.Request) {
	// Do not use authBody: the body is binary and is intentionally streamed.
	if role := h.role(r); role != "client" && role != "admin" {
		if role == "" {
			reply(w, nil, problem("unauthorized", "authentication required"))
		} else {
			reply(w, nil, problem("forbidden", "direct execution credential required"))
		}
		return
	}
	h.receiveBinary(w, r, binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{
		ID: r.PathValue("id"), Size: r.ContentLength, SHA256: r.Header.Get("X-Content-SHA256"),
	}}, func(*store.Tx) error { return nil })
}

func (h *HTTP) putArtifact(w http.ResponseWriter, r *http.Request) {
	id, worker, cmd := r.PathValue("id"), r.Header.Get("X-Worker-ID"), r.Header.Get("X-Command-ID")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	h.receiveBinary(w, r, binaryRecord{Kind: "artifact", WorkerID: worker, CommandID: cmd, BlobMetadata: protocol.BlobMetadata{
		ID: id, Size: r.ContentLength, SHA256: r.Header.Get("X-Content-SHA256"),
	}}, func(t *store.Tx) error { return h.core.verifyArtifactUpload(t, id, worker, cmd, token) })
}

func (h *HTTP) receiveBinary(w http.ResponseWriter, r *http.Request, blob binaryRecord, validate func(*store.Tx) error) {
	r.Close = true
	w.Header().Set("Connection", "close")
	var chunk *chunkRange
	if value := r.Header.Get("Content-Range"); value != "" {
		parsed, err := parseChunkRange(value, r.ContentLength)
		if err != nil {
			reply(w, nil, err)
			return
		}
		chunk = &parsed
		blob.Size = parsed.total
	}
	if !protocol.ValidBlob(blob.Size, blob.SHA256) || !protocol.ValidTransferID(blob.ID) {
		reply(w, nil, problem("invalid", "valid file ID, total size and X-Content-SHA256 required"))
		return
	}
	controller := http.NewResponseController(w)
	// The ordinary response deadline must not expire while a healthy
	// upload is still reading its request body (or checking its final hash).
	// Read progress is bounded independently; renew the write deadline
	// when there is actually a response to send.
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		reply(w, nil, problem("unavailable", "binary body deadline unavailable"))
		return
	}
	body := transferReader{controller, r.Body}
	var value any
	var err error
	if chunk != nil {
		value, err = h.core.putBinaryChunk(r.Context(), blob, *chunk, body, validate)
	} else {
		value, err = h.core.putBinary(r.Context(), blob, body, validate)
	}
	if e := controller.SetWriteDeadline(time.Now().Add(transferIdle)); e != nil {
		reply(w, nil, problem("unavailable", "binary response deadline unavailable"))
		return
	}
	var offsetErr *uploadOffsetError
	if errors.As(err, &offsetErr) {
		jsonOut(w, http.StatusConflict, offsetErr.progress)
		return
	}
	reply(w, value, err)
}

func (h *HTTP) workerUpload(w http.ResponseWriter, r *http.Request) {
	worker := r.Header.Get("X-Worker-ID")
	execution := r.URL.Query().Get("execution_id")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	// Authenticate before looking up the file ID.
	if err := h.core.AuthenticateWorker(r.Context(), worker, token); err != nil {
		reply(w, nil, err)
		return
	}
	f, blob, err := h.core.openBinary(r.Context(), "input:"+r.PathValue("id"), func(t *store.Tx, b binaryRecord) error {
		var wr workerRecord
		if e := t.Get("workers", worker, &wr); e != nil || wr.Revoked || !same(wr.TokenHash, digest(token)) {
			return problem("unauthorized", "worker credential invalid")
		}
		if execution == "" || b.WorkerID != worker || b.ExecutionID != execution {
			return problem("forbidden", "attachment is not assigned to this execution")
		}
		var e protocol.Execution
		if err := t.Get("executions", execution, &e); err != nil || !protocol.Active(e.State) {
			return problem("conflict", "attachment execution is no longer active")
		}
		return nil
	})
	if err != nil {
		reply(w, nil, err)
		return
	}
	defer f.Close()
	serveBinary(w, r, blob.ID, blob.SHA256, f)
}

func (h *HTTP) artifactMetadata(r *http.Request, id string) (protocol.Event, artifactResponse, error) {
	event, err := h.core.artifact(r.Context(), id)
	var data artifactResponse
	if err != nil {
		return event, data, err
	}
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return event, data, err
	}
	if event.Type == "thread.artifact_ready" {
		data.DownloadURL = h.operator.publicURL() + "/download/" + url.PathEscape(id)
		if !data.Streamed {
			data.Size = int64(len(data.Data))
			data.SHA256 = digest(string(data.Data))
		}
	}
	return event, data, nil
}

func (h *HTTP) artifactContent(w http.ResponseWriter, r *http.Request) {
	event, data, err := h.artifactMetadata(r, r.PathValue("id"))
	if err != nil {
		reply(w, nil, err)
		return
	}
	if event.Type != "thread.artifact_ready" {
		reply(w, nil, problem("conflict", "artifact not available"))
		return
	}
	if !data.Streamed {
		serveBinary(w, r, data.Name, data.SHA256, bytes.NewReader(data.Data))
		return
	}
	f, _, err := h.core.openBinary(r.Context(), "artifact:"+data.ID, func(t *store.Tx, b binaryRecord) error {
		if b.Size != data.Size || b.SHA256 != data.SHA256 || b.CommandID != data.CommandID {
			return errors.New("artifact binary metadata mismatch")
		}
		return nil
	})
	if err != nil {
		reply(w, nil, err)
		return
	}
	defer f.Close()
	serveBinary(w, r, data.Name, data.SHA256, f)
}

func serveBinary(w http.ResponseWriter, r *http.Request, name, hash string, body io.ReadSeeker) {
	filename := path.Base(strings.ReplaceAll(name, "\\", "/"))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("X-Content-SHA256", hash)
	// ServeContent provides range support for resumable downloads while the
	// hash represents the complete immutable file.
	http.ServeContent(transferWriter{w}, r, filename, time.Time{}, body)
}

func (h *HTTP) artifactPage(w http.ResponseWriter, r *http.Request) {
	if !operatorGET(w, r) {
		return
	}
	session := h.operator.session(r, h.core.now())
	if session.secret == "" {
		base := h.operator.prefix + "/operator"
		page := reviewPage{Title: "Artifact download", Login: true, Download: true, PasskeyURL: base}
		if h.operator.passkeys != nil {
			page.ScriptURL = base + "/passkey.js"
		}
		writeReview(w, http.StatusOK, page)
		return
	}
	if r.URL.Query().Get("file") == "1" {
		h.artifactContent(w, r)
		return
	}
	event, data, err := h.artifactMetadata(r, r.PathValue("id"))
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	if event.Type != "thread.artifact_ready" {
		h.reviewError(w, r, problem("conflict", "artifact retrieval failed: "+data.Reason))
		return
	}
	page := reviewPage{Title: "Artifact download", Download: true, DownloadURL: h.reviewPublicPath(r) + "?file=1",
		Fields: []reviewField{{"Name", data.Name}, {"Size", fmt.Sprintf("%d bytes", data.Size)}, {"SHA-256", data.SHA256}}}
	writeReview(w, http.StatusOK, page)
}

func (h *HTTP) artifactLogin(w http.ResponseWriter, r *http.Request) {
	h.reviewSubmit(w, r, func(w http.ResponseWriter, r *http.Request) {
		h.reviewError(w, r, problem("invalid", "no action required to download an artifact"))
	})
}
