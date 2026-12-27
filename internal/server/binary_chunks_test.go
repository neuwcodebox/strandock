package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/store"
)

func TestChunkedUploadDurableResumeAndIdempotence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "server.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	c := NewCore(db)
	content := "abcdefgh"
	r := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: "file", Size: 8, SHA256: digest(content)}}
	verify := func(*store.Tx) error { return nil }
	put := func(start, end int64, data string) (protocol.UploadProgress, error) {
		return c.putBinaryChunk(ctx, r, chunkRange{start, end, 8}, strings.NewReader(data), verify)
	}
	first, err := put(0, 3, "abcd")
	if err != nil || first.Offset != 4 || first.Complete {
		t.Fatalf("first acknowledgement %+v %v", first, err)
	}
	if f, _, err := c.openBinary(ctx, r.key(), func(*store.Tx, binaryRecord) error { return nil }); err == nil {
		f.Close()
		t.Fatal("partial file accessible")
	}
	duplicate, err := put(0, 3, "abcd")
	if err != nil || duplicate != first {
		t.Fatalf("lost ACK replay %+v %v", duplicate, err)
	}
	if _, err = put(0, 3, "fake"); err == nil {
		t.Fatal("different retransmit accepted")
	}
	if _, err = put(5, 7, "fgh"); err == nil {
		t.Fatal("out-of-order chunk accepted")
	} else {
		var offsetErr *uploadOffsetError
		if !errors.As(err, &offsetErr) || offsetErr.progress.Offset != 4 || !offsetErr.progress.OffsetMismatch {
			t.Fatalf("missing expected offset: %v", err)
		}
	}
	if _, err = put(2, 5, "cdef"); err == nil {
		t.Fatal("overlapping, uncommitted range accepted")
	}
	// Simulate a process dying while appending a chunk but before committing
	// its offset: the next server must truncate the uncommitted suffix.
	f, err := os.OpenFile(c.binary.partialFilename(r.key()), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("uncommitted"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c = NewCore(db)
	ready, err := put(4, 7, "efgh")
	if err != nil || !ready.Complete || ready.Offset != 8 {
		t.Fatalf("final acknowledgement %+v %v", ready, err)
	}
	replay, err := put(4, 7, "efgh")
	if err != nil || replay != ready {
		t.Fatalf("lost final ACK replay %+v %v", replay, err)
	}
	f, _, err = c.openBinary(ctx, r.key(), func(*store.Tx, binaryRecord) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(got) != content {
		t.Fatalf("published wrong bytes %q %v", got, err)
	}
	if _, err = os.Stat(c.binary.partialFilename(r.key())); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial retained after successful publish")
	}
}

func TestChunkedUploadFinalRenameRecoveryAndCleanup(t *testing.T) {
	c, ctx := newLimitedCore(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	verify := func(*store.Tx) error { return nil }
	r := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: "recover", Size: 4, SHA256: digest("file")}}
	if _, err := c.putBinaryChunk(ctx, r, chunkRange{0, 1, 4}, strings.NewReader("fi"), verify); err != nil {
		t.Fatal(err)
	}
	// The last chunk was durably committed and renamed, then the process
	// died before inserting the completed file metadata.
	path := c.binary.partialFilename(r.key())
	if err := os.WriteFile(path, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, c.binary.filename(r.key())); err != nil {
		t.Fatal(err)
	}
	if err := c.db.Update(ctx, func(t *store.Tx) error {
		return t.Put("binary_partials", r.key(), binaryPartial{binaryRecord: r, Offset: 4, UpdatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	ready, err := c.putBinaryChunk(ctx, r, chunkRange{2, 3, 4}, strings.NewReader("le"), verify)
	if err != nil || !ready.Complete {
		t.Fatalf("failed finalization recovery %+v %v", ready, err)
	}
	r.ID = "stale"
	if _, err := c.putBinaryChunk(ctx, r, chunkRange{0, 1, 4}, strings.NewReader("fi"), verify); err != nil {
		t.Fatal(err)
	}
	now = now.Add(uploadRetention + time.Minute)
	if err := c.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(c.binary.partialFilename(r.key())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale partial not removed: %v", err)
	}
	_, err = c.putBinaryChunk(ctx, r, chunkRange{2, 3, 4}, strings.NewReader("le"), verify)
	var off *uploadOffsetError
	if !errors.As(err, &off) || off.progress.Offset != 0 {
		t.Fatalf("expired upload must restart at zero: %v", err)
	}
}

func TestChunkedUploadValidatesFinalDigestAndReservesQuota(t *testing.T) {
	c, ctx := newLimitedCore(t)
	verify := func(*store.Tx) error { return nil }
	r := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: "invalid", Size: 4, SHA256: digest("good")}}
	if _, err := c.putBinaryChunk(ctx, r, chunkRange{0, 1, 4}, strings.NewReader("ba"), verify); err != nil {
		t.Fatal(err)
	}
	if _, err := c.putBinaryChunk(ctx, r, chunkRange{2, 3, 4}, strings.NewReader("dd"), verify); err == nil {
		t.Fatal("bad full SHA accepted")
	}
	if _, err := os.Stat(c.binary.partialFilename(r.key())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bad partial retained: %v", err)
	}
	if _, err := c.putBinaryChunk(ctx, r, chunkRange{0, 1, 4}, strings.NewReader("go"), verify); err != nil {
		t.Fatal(err)
	}
	// Retained partial metadata reserves its complete declared size, not
	// just written bytes. Even after a restart, another upload cannot
	// ignore that reservation and overcommit the binary store.
	if err := c.db.Update(ctx, func(t *store.Tx) error {
		other := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: "reserved", Size: binaryQuota, SHA256: digest("irrelevant")}}
		return t.Put("binary_partials", other.key(), binaryPartial{binaryRecord: other, UpdatedAt: c.now()})
	}); err != nil {
		t.Fatal(err)
	}
	another := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: "another", Size: 1, SHA256: digest("x")}}
	_, err := c.putBinary(ctx, another, strings.NewReader("x"), verify)
	errorCode(t, err, "capacity")
	_, err = c.putBinaryChunk(ctx, another, chunkRange{0, 0, 1}, strings.NewReader("x"), verify)
	errorCode(t, err, "capacity")
}

func TestChunkedUploadRejectsInvalidRanges(t *testing.T) {
	for _, r := range []string{"", "bytes 0-4/4", "bytes -1-2/4", "bytes 0-3/99999999999999", "bytes 0-3/4 invalid", "bytes 0-3/*", "bytes 3-1/4"} {
		if _, err := parseChunkRange(r, 4); err == nil {
			t.Fatalf("invalid range accepted: %s", r)
		}
	}
	if _, err := parseChunkRange("bytes 0-3/4", 3); err == nil {
		t.Fatal("wrong Content-Length accepted")
	}
	if _, err := parseChunkRange("bytes 0-16777216/16777217", 16777217); err == nil {
		t.Fatal("oversized chunk accepted")
	}
	if _, err := parseChunkRange("bytes 0-3/4", 4); err != nil {
		t.Fatal(err)
	}
}

type interruptedReader struct{ read bool }

func (r *interruptedReader) Read(p []byte) (int, error) {
	if r.read {
		return 0, io.ErrUnexpectedEOF
	}
	r.read = true
	return copy(p, []byte("e")), nil
}
func TestInterruptedChunkDoesNotAdvanceOffset(t *testing.T) {
	c, ctx := newLimitedCore(t)
	verify := func(*store.Tx) error { return nil }
	r := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: "partial", Size: 8, SHA256: digest("abcdefgh")}}
	if _, err := c.putBinaryChunk(ctx, r, chunkRange{0, 3, 8}, strings.NewReader("abcd"), verify); err != nil {
		t.Fatal(err)
	}
	_, err := c.putBinaryChunk(ctx, r, chunkRange{4, 7, 8}, &interruptedReader{}, verify)
	errorCode(t, err, "unavailable")
	if info, err := os.Stat(c.binary.partialFilename(r.key())); err != nil || info.Size() != 4 {
		t.Fatalf("interrupted chunk grew committed file: %v", err)
	}
	progress, err := c.putBinaryChunk(ctx, r, chunkRange{4, 7, 8}, strings.NewReader("efgh"), verify)
	if err != nil || !progress.Complete || progress.Offset != 8 {
		t.Fatalf("interrupted chunk retry: %+v %v", progress, err)
	}
}

type recordingBinaryDeadlines struct {
	*httptest.ResponseRecorder
	writes []time.Time
	reads  []time.Time
}

func (w *recordingBinaryDeadlines) SetWriteDeadline(deadline time.Time) error {
	w.writes = append(w.writes, deadline)
	return nil
}
func (w *recordingBinaryDeadlines) SetReadDeadline(deadline time.Time) error {
	w.reads = append(w.reads, deadline)
	return nil
}

type uploadDeadlineReader struct {
	w    *recordingBinaryDeadlines
	t    *testing.T
	data *strings.Reader
}

func (r uploadDeadlineReader) Read(p []byte) (int, error) {
	if len(r.w.writes) == 0 || !r.w.writes[len(r.w.writes)-1].IsZero() {
		r.t.Error("finite response deadline during binary upload")
	}
	if len(r.w.reads) == 0 || r.w.reads[len(r.w.reads)-1].IsZero() {
		r.t.Error("missing upload read inactivity deadline")
	}
	return r.data.Read(p)
}

func TestUploadResponseDeadlineStartsAfterBody(t *testing.T) {
	c, _ := newLimitedCore(t)
	h := &HTTP{core: c, transferSlots: make(chan struct{}, 1)}
	w := &recordingBinaryDeadlines{ResponseRecorder: httptest.NewRecorder()}
	data := "upload"
	r := httptest.NewRequest(http.MethodPut, "/v1/uploads/file", uploadDeadlineReader{w, t, strings.NewReader(data)})
	r.ContentLength = int64(len(data))
	record := binaryRecord{Kind: "input", BlobMetadata: protocol.BlobMetadata{ID: "file", Size: int64(len(data)), SHA256: digest(data)}}
	h.transferResponse(w, r, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.receiveBinary(w, r, record, func(*store.Tx) error { return nil })
	}))
	if w.Code != http.StatusOK || len(w.writes) != 3 || w.writes[0].IsZero() || !w.writes[1].IsZero() || w.writes[2].IsZero() {
		t.Fatalf("unexpected upload response/deadlines %d %+v", w.Code, w.writes)
	}
}
