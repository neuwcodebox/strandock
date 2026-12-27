package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

// Send large files in independently retryable requests so HTTP gateways do
// not need to accept an entire multi-gigabyte request body. The server owns
// the durable offset and a restarted client can replay already stored chunks.
func uploadChunks(ctx context.Context, cl *http.Client, source io.ReadSeeker, meta protocol.BlobMetadata, newRequest func(io.Reader) (*http.Request, error), firstRetry func(), idle time.Duration) error {
	var offset int64
	warned := false
	warn := func() {
		if !warned {
			warned = true
			if firstRetry != nil {
				firstRetry()
			}
		}
	}
	for attempt := 0; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := source.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		length := min(int64(protocol.MaxTransferChunkBytes), meta.Size-offset)
		req, err := newRequest(io.NopCloser(io.LimitReader(source, length)))
		if err != nil {
			return err
		}
		req.ContentLength = length
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Content-SHA256", meta.SHA256)
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, meta.Size))
		// A completed upload or mismatched offset may be acknowledged before
		// the body is needed. Avoid sending another 16 MiB unnecessarily.
		req.Header.Set("Expect", "100-continue")
		resp, err := doWithProgress(ctx, cl, req, idle)
		if err == nil {
			status := resp.StatusCode
			if status == http.StatusOK || status == http.StatusConflict {
				var response struct {
					protocol.UploadProgress
					Code string `json:"code"`
				}
				// Decode a small result. On a conflict it is either the
				// offset-specific response or the ordinary Problem shape.
				err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&response)
				resp.Body.Close()
				if err == nil {
					progress := response.UploadProgress
					if progress.BlobMetadata == meta && progress.Offset >= 0 && progress.Offset <= meta.Size {
						if status == http.StatusConflict && progress.OffsetMismatch && !progress.Complete && progress.Offset != offset && progress.Offset < meta.Size {
							// The durable partial may have expired during a
							// long outage. The server explicitly identifies
							// the position to recreate, not just a generic 409.
							offset = progress.Offset
							attempt = 0
							continue
						}
						if status == http.StatusOK && !progress.OffsetMismatch && progress.Offset >= offset+length {
							if progress.Complete && progress.Offset == meta.Size {
								return nil
							}
							if !progress.Complete && progress.Offset < meta.Size {
								offset = progress.Offset
								attempt = 0
								continue
							}
						}
						return errors.New("invalid binary upload offset acknowledgement")
					}
					// A generic conflict may be a temporarily unavailable
					// storage write, so decode the usual Code separately.
					// Reuse a decoded code below by including it in the shape.
					if status == http.StatusOK {
						return errors.New("uploaded binary metadata mismatch")
					}
					if response.Code != "unavailable" {
						return errors.New("binary upload conflict")
					}
					// Retry the same chunk after an interrupted server-side read.
				}
				var syntax *json.SyntaxError
				var wrongType *json.UnmarshalTypeError
				if errors.As(err, &syntax) || errors.As(err, &wrongType) || status == http.StatusConflict && resp.ContentLength == 0 {
					return errors.New("invalid chunk upload response")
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
		if err = waitRetry(ctx, attempt, warn); err != nil {
			return err
		}
		attempt++
	}
}
