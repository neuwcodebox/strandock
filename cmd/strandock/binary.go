package main

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/transfer"
)

type localUpload struct {
	source string
	input  protocol.FileInput
}

func prepareUploads(ctx context.Context, attachments []string, requestID string) ([]localUpload, error) {
	out := make([]localUpload, 0, len(attachments))
	files := make([]protocol.FileInput, 0, len(attachments))
	for _, arg := range attachments {
		name, source, ok := strings.Cut(arg, "=")
		if !ok {
			source = arg
			name = filepath.Base(source)
		}
		f, err := os.Open(source)
		if err != nil {
			return nil, fmt.Errorf("open attachment: %w", err)
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() > protocol.MaxTransferBytes {
			f.Close()
			return nil, errors.New("attachment must be a regular file within the binary transfer size limit")
		}
		n, sum, err := transfer.Hash(ctx, f)
		closeErr := f.Close()
		if err != nil || closeErr != nil || n != st.Size() {
			return nil, errors.New("attachment changed while hashing")
		}
		// Preserve idempotence when a caller repeats the same start request.
		id := sha256.Sum256([]byte(requestID + "\x00" + name + "\x00" + sum))
		in := protocol.FileInput{Path: filepath.ToSlash(name), BlobID: strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(id[:8])), Size: n, SHA256: sum}
		files = append(files, in)
		out = append(out, localUpload{source, in})
	}
	if _, err := protocol.ValidateAttachments(files); err != nil {
		return nil, err
	}
	return out, nil
}

func uploadFiles(ctx context.Context, base, token string, uploads []localUpload) ([]protocol.FileInput, error) {
	client := transfer.Client()
	defer client.CloseIdleConnections()
	files := make([]protocol.FileInput, 0, len(uploads))
	for _, u := range uploads {
		f, err := os.Open(u.source)
		if err != nil {
			return nil, err
		}
		input := u.input
		err = transfer.Upload(ctx, client, f, protocol.BlobMetadata{ID: input.BlobID, Size: input.Size, SHA256: input.SHA256},
			func(body io.Reader) (*http.Request, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodPut, strings.TrimRight(base, "/")+"/v1/uploads/"+url.PathEscape(input.BlobID), body)
				if err == nil {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				return req, err
			}, func() { fmt.Fprintln(os.Stderr, "Attachment transfer interrupted; retrying.") })
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			return nil, errors.Join(err, closeErr)
		}
		files = append(files, input)
	}

	return files, nil
}

type streamedArtifact struct {
	Name        string `json:"name"`
	Streamed    bool   `json:"streamed"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	DownloadURL string `json:"download_url"`
}

func readStreamedArtifact(ctx context.Context, base, token, id string, body []byte, raw bool, output string) (bool, error) {
	var event protocol.Event
	if json.Unmarshal(body, &event) != nil || event.Type != "thread.artifact_ready" {
		return false, nil
	}
	var data streamedArtifact
	if json.Unmarshal(event.Data, &data) != nil || !data.Streamed {
		return false, nil
	}
	if raw {
		_, err := os.Stdout.Write(body)
		return true, err
	}
	if !protocol.ValidBlob(data.Size, data.SHA256) {
		return true, errors.New("invalid artifact binary metadata")
	}
	if output == "" {
		_, err := fmt.Fprintf(os.Stdout, "Artifact: %s (%d bytes)\nUse --output to save the contents.\nDownload: %s\n", oneLine(data.Name), data.Size, oneLine(data.DownloadURL))
		return true, err
	}
	if err := downloadBinary(ctx, base, token, id, output, data); err != nil {
		return true, err
	}
	_, err := fmt.Fprintf(os.Stdout, "Saved %s (%d bytes) to %s.\n", oneLine(data.Name), data.Size, oneLine(output))
	return true, err
}

func downloadBinary(ctx context.Context, base, token, id, output string, data streamedArtifact) error {
	if _, err := os.Lstat(output); err == nil {
		return errors.New("artifact output already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(output), ".strandock-download-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	client := transfer.Client()
	defer client.CloseIdleConnections()
	err = transfer.Download(ctx, client, f, protocol.BlobMetadata{ID: id, Size: data.Size, SHA256: data.SHA256},
		func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/v1/artifacts/"+url.PathEscape(id)+"/content", nil)
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			return req, err
		}, func() { fmt.Fprintln(os.Stderr, "Artifact transfer interrupted; resuming.") })
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	// Publish a verified file without overwriting a concurrent destination.
	return os.Link(f.Name(), output)
}
