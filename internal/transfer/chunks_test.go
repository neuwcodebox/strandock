package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func TestChunkedUploadRetriesAndResumesServerOffset(t *testing.T) {
	data := bytes.Repeat([]byte{4, 8}, protocol.MaxTransferChunkBytes/2+1)
	meta := blob(data)
	firstLength := int64(protocol.MaxTransferChunkBytes)
	firstRange := fmt.Sprintf("bytes 0-%d/%d", firstLength-1, meta.Size)
	finalRange := fmt.Sprintf("bytes %d-%d/%d", firstLength, meta.Size-1, meta.Size)
	attempts := 0
	cl := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		attempts++
		wantStart, wantLength, wantRange := int64(0), firstLength, firstRange
		if attempts == 3 || attempts == 5 {
			wantStart, wantLength, wantRange = firstLength, meta.Size-firstLength, finalRange
		}
		received, err := io.ReadAll(r.Body)
		if err != nil || r.ContentLength != wantLength || r.Header.Get("Content-Range") != wantRange || r.Header.Get("X-Content-SHA256") != meta.SHA256 ||
			!bytes.Equal(received, data[wantStart:wantStart+wantLength]) {
			t.Errorf("invalid chunk attempt %d: range=%s length=%d err=%v", attempts, r.Header.Get("Content-Range"), len(received), err)
			return &http.Response{StatusCode: 400, Body: http.NoBody, Header: make(http.Header)}, nil
		}
		// Commit the first range but lose its response. A later outage
		// expires the server's partial; explicit expected offset restarts it.
		if attempts == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		status := http.StatusOK
		progress := protocol.UploadProgress{BlobMetadata: meta, Offset: firstLength}
		if attempts == 3 {
			status = http.StatusConflict
			progress.Offset = 0
			progress.OffsetMismatch = true
		}
		if attempts == 5 {
			progress.Offset = meta.Size
			progress.Complete = true
		}
		encoded, _ := json.Marshal(progress)
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(encoded)), Header: make(http.Header)}, nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	notices := 0
	if err := uploadWithIdle(ctx, cl, bytes.NewReader(data), meta, func(body io.Reader) (*http.Request, error) {
		return http.NewRequest(http.MethodPut, "http://localhost/file", body)
	}, func() { notices++ }, time.Second); err != nil {
		t.Fatal(err)
	}
	if attempts != 5 || notices != 1 {
		t.Fatalf("unexpected attempts %d notifications %d", attempts, notices)
	}
}
