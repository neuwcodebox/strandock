// Package transfer implements the binary HTTP file contract for CLI and workers.
package transfer

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func Client() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 2 * time.Minute
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
func Reader(ctx context.Context, r io.Reader) io.Reader { return contextReader{ctx, r} }

func Hash(ctx context.Context, f io.ReadSeeker) (int64, string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(Reader(ctx, f), protocol.MaxTransferBytes+1))
	if err != nil {
		return 0, "", err
	}
	if n > protocol.MaxTransferBytes {
		return 0, "", errors.New("file exceeds binary transfer size limit")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

type observedWriter struct {
	io.Writer
	err error
}

func (w *observedWriter) Write(p []byte) (int, error) {
	n, e := w.Writer.Write(p)
	if e == nil && n != len(p) {
		e = io.ErrShortWrite
	}
	if e != nil {
		w.err = e
	}
	return n, e
}

func failure(resp *http.Response) (bool, error) {
	defer resp.Body.Close()
	var p struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&p)
	status := resp.StatusCode
	return status == http.StatusTooManyRequests || status >= 500 && status != http.StatusInsufficientStorage ||
			status == http.StatusConflict && p.Code == "unavailable",
		fmt.Errorf("binary transfer failed: HTTP %d", status)
}

func permanentNetworkError(err error) bool {
	// A TLS verification error is a trust failure, not a temporary outage.
	var cert *tls.CertificateVerificationError
	return errors.As(err, &cert)
}

func waitRetry(ctx context.Context, attempt int, firstRetry func()) error {
	if attempt == 0 && firstRetry != nil {
		firstRetry()
	}
	timer := time.NewTimer(time.Duration(1<<min(attempt, 5)) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Upload uses the same immutable ID and checksum for every retry. A server
// may commit before the response reaches the client; replay is idempotent.
func Upload(ctx context.Context, cl *http.Client, source io.ReadSeeker, meta protocol.BlobMetadata, newRequest func(io.Reader) (*http.Request, error), firstRetry func()) error {
	if !protocol.ValidBlob(meta.Size, meta.SHA256) {
		return errors.New("invalid binary metadata")
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := source.Seek(0, io.SeekStart); err != nil {
			return err
		}
		req, err := newRequest(io.NopCloser(io.LimitReader(source, meta.Size)))
		if err != nil {
			return err
		}
		req.ContentLength = meta.Size
		if meta.Size == 0 {
			req.Body = http.NoBody
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Content-SHA256", meta.SHA256)
		resp, err := cl.Do(req)
		if err == nil {
			if resp.StatusCode == http.StatusOK {
				var got protocol.BlobMetadata
				err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&got)
				resp.Body.Close()
				if err == nil {
					if got == meta {
						return nil
					}
					return errors.New("uploaded binary metadata mismatch")
				}
				if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
					return errors.New("invalid upload response metadata")
				}
			} else {
				transient, statusErr := failure(resp)
				if !transient {
					return statusErr
				}
			}
		} else if permanentNetworkError(err) {
			return err
		}
		if err = waitRetry(ctx, attempt, firstRetry); err != nil {
			return err
		}
	}
}

// Download keeps its partial bytes and hash across interrupted connections,
// resuming by exact byte offset. The caller publishes the destination only
// after this function returns success.
func Download(ctx context.Context, cl *http.Client, dst io.Writer, meta protocol.BlobMetadata, newRequest func() (*http.Request, error), firstRetry func()) error {
	if !protocol.ValidBlob(meta.Size, meta.SHA256) {
		return errors.New("invalid binary metadata")
	}
	h := sha256.New()
	var offset int64
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := newRequest()
		if err != nil {
			return err
		}
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		resp, err := cl.Do(req)
		if err == nil {
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
				if resp.Header.Get("X-Content-SHA256") != meta.SHA256 ||
					resp.ContentLength >= 0 && resp.ContentLength != meta.Size-offset ||
					offset > 0 && (resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", offset, meta.Size-1, meta.Size)) ||
					offset == 0 && resp.StatusCode != http.StatusOK {
					resp.Body.Close()
					return errors.New("binary download metadata mismatch")
				}
				writer := &observedWriter{Writer: io.MultiWriter(dst, h)}
				n, _ := io.Copy(writer, io.LimitReader(resp.Body, meta.Size-offset+1))
				resp.Body.Close()
				offset += n
				if writer.err != nil {
					return writer.err
				}
				if offset > meta.Size {
					return errors.New("binary download exceeds declared size")
				}
				if offset == meta.Size {
					if hex.EncodeToString(h.Sum(nil)) != meta.SHA256 {
						return errors.New("binary download SHA-256 mismatch")
					}
					return nil
				}
				// A premature EOF/read failure resumes from the accumulated
				// prefix rather than discarding it or exposing a partial file.
			} else {
				transient, statusErr := failure(resp)
				if !transient {
					return statusErr
				}
			}
		} else if permanentNetworkError(err) {
			return err
		}
		if err = waitRetry(ctx, attempt, firstRetry); err != nil {
			return err
		}
	}
}
