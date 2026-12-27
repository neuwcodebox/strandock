package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func blob(data []byte) protocol.BlobMetadata {
	digest := sha256.Sum256(data)
	return protocol.BlobMetadata{ID: "file", Size: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}
}

func TestIdleDownloadResumesFromPartialBody(t *testing.T) {
	data := []byte("exact file contents")
	meta := blob(data)
	prefix := len(data) / 2
	var attempts atomic.Int32
	disconnected := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-SHA256", meta.SHA256)
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.Write(data[:prefix])
			w.(http.Flusher).Flush()
			// The headers and first bytes have arrived, but the remainder
			// never comes. A header deadline alone cannot recover this.
			<-r.Context().Done()
			close(disconnected)
			return
		}
		if got := r.Header.Get("Range"); got != fmt.Sprintf("bytes=%d-", prefix) {
			t.Errorf("resumed Range = %q", got)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)-prefix))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", prefix, len(data)-1, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(data[prefix:])
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl := Client()
	defer cl.CloseIdleConnections()
	var out bytes.Buffer
	if err := downloadWithIdle(ctx, cl, &out, meta, func() (*http.Request, error) {
		return http.NewRequest(http.MethodGet, srv.URL, nil)
	}, nil, 300*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) || attempts.Load() != 2 {
		t.Fatalf("download not resumed correctly: %q, attempts %d", out.Bytes(), attempts.Load())
	}
	select {
	case <-disconnected:
	case <-ctx.Done():
		t.Fatal("stalled request was not cancelled")
	}
}

func TestIdleUploadResponseRetriesSameFile(t *testing.T) {
	data := []byte("immutable upload")
	meta := blob(data)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actual, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(actual, data) || r.URL.Path != "/file" || r.Header.Get("X-Content-SHA256") != meta.SHA256 {
			t.Errorf("upload changed: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if attempts.Add(1) == 1 {
			w.Write([]byte(`{"blob_id":"file",`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		json.NewEncoder(w).Encode(meta)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl := Client()
	defer cl.CloseIdleConnections()
	if err := uploadWithIdle(ctx, cl, bytes.NewReader(data), meta, func(body io.Reader) (*http.Request, error) {
		return http.NewRequest(http.MethodPut, srv.URL+"/file", body)
	}, nil, 300*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected retry after stalled upload response, attempts=%d", attempts.Load())
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func metadataResponse(meta protocol.BlobMetadata) *http.Response {
	body, _ := json.Marshal(meta)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Header: make(http.Header)}
}

func TestIdleSendingUploadBodyRetriesSameFile(t *testing.T) {
	data := []byte("upload stream")
	meta := blob(data)
	var attempts int
	cl := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		attempts++
		if attempts == 1 {
			// Simulate transport backpressure after it has read a prefix:
			// no additional body reads and no response headers can arrive.
			if _, err := io.ReadFull(r.Body, make([]byte, 3)); err != nil {
				return nil, err
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		got, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(got, data) || r.ContentLength != meta.Size || r.Header.Get("X-Content-SHA256") != meta.SHA256 {
			return nil, errors.New("upload was not rewound")
		}
		return metadataResponse(meta), nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := uploadWithIdle(ctx, cl, bytes.NewReader(data), meta, func(body io.Reader) (*http.Request, error) {
		return http.NewRequest(http.MethodPut, "http://localhost/file", body)
	}, nil, 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("expected exactly one retry, got %d attempts", attempts)
	}
}

func TestSlowProgressRenewsIdleDeadline(t *testing.T) {
	const idle = 800 * time.Millisecond
	data := []byte("abcdefghi")
	meta := blob(data)
	// A transfer with a total duration above the idle deadline should
	// complete in one attempt when each chunk keeps making progress.
	t.Run("upload", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		attempts := 0
		cl := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			attempts++
			var got []byte
			buf := make([]byte, 1)
			for i := range data {
				if i > 0 {
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-time.After(150 * time.Millisecond):
					}
				}
				if _, err := io.ReadFull(r.Body, buf); err != nil {
					return nil, err
				}
				got = append(got, buf[0])
			}
			if !bytes.Equal(got, data) {
				return nil, errors.New("upload changed")
			}
			return metadataResponse(meta), nil
		})}
		if err := uploadWithIdle(ctx, cl, bytes.NewReader(data), meta, func(body io.Reader) (*http.Request, error) {
			return http.NewRequest(http.MethodPut, "http://localhost/file", body)
		}, nil, idle); err != nil {
			t.Fatal(err)
		}
		if attempts != 1 {
			t.Fatalf("healthy upload retried: %d", attempts)
		}
	})
	t.Run("download", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("X-Content-SHA256", meta.SHA256)
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			for i, b := range data {
				if i > 0 {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(150 * time.Millisecond):
					}
				}
				w.Write([]byte{b})
				w.(http.Flusher).Flush()
			}
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cl := Client()
		defer cl.CloseIdleConnections()
		var out bytes.Buffer
		if err := downloadWithIdle(ctx, cl, &out, meta, func() (*http.Request, error) {
			return http.NewRequest(http.MethodGet, srv.URL, nil)
		}, nil, idle); err != nil {
			t.Fatal(err)
		}
		if attempts.Load() != 1 || !bytes.Equal(out.Bytes(), data) {
			t.Fatalf("healthy download retried: attempts=%d, bytes=%q", attempts.Load(), out.Bytes())
		}
	})
}

func TestCancelStalledTransferDoesNotRetry(t *testing.T) {
	for _, method := range []string{"upload", "download"} {
		t.Run(method, func(t *testing.T) {
			data := []byte("content")
			meta := blob(data)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			entered := make(chan struct{})
			done := make(chan error, 1)
			var retried atomic.Bool
			cl := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				close(entered)
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			go func() {
				retry := func() { retried.Store(true) }
				if method == "upload" {
					done <- uploadWithIdle(ctx, cl, bytes.NewReader(data), meta, func(body io.Reader) (*http.Request, error) {
						return http.NewRequest(http.MethodPut, "http://localhost/file", body)
					}, retry, time.Minute)
				} else {
					done <- downloadWithIdle(ctx, cl, io.Discard, meta, func() (*http.Request, error) {
						return http.NewRequest(http.MethodGet, "http://localhost/file", nil)
					}, retry, time.Minute)
				}
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("request never began")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) || retried.Load() {
					t.Fatalf("cancelled transfer retried or returned wrong error: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("cancelled transfer did not stop")
			}
		})
	}
}

// A complete invalid metadata response remains a permanent protocol error.
func TestInvalidUploadMetadataNotRetried(t *testing.T) {
	data := []byte("x")
	meta := blob(data)
	var attempts int
	cl := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		attempts++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"blob_id":1}`)), Header: make(http.Header)}, nil
	})}
	if err := uploadWithIdle(context.Background(), cl, bytes.NewReader(data), meta, func(body io.Reader) (*http.Request, error) {
		return http.NewRequest(http.MethodPut, "http://localhost/file", body)
	}, nil, time.Second); err == nil || attempts != 1 {
		t.Fatalf("invalid metadata must not retry: err=%v attempts=%d", err, attempts)
	}
}
