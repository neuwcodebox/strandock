package protocol

import (
	"encoding/hex"
	"errors"
	"strings"
)

const (
	MaxAttachmentFiles            = 128
	MaxAttachmentDirectories      = 256
	MaxAttachmentDepth            = 16
	MaxAttachmentPathBytes        = 1024
	MaxAttachmentFileBytes        = 1 << 20
	MaxAttachmentBytes            = 2 << 20
	MaxTransferChunkBytes         = 16 << 20
	MaxTransferBytes              = 2 << 30
	MaxTransferredAttachmentBytes = 4 << 30
	AttachmentStageDir            = ".strandock-attachment-stage"
)

type AttachmentFootprint struct {
	Entries int
	Bytes   int64
}

// ValidateAttachments bounds both content and the number of filesystem
// entries before any file or directory is created. Portable, case-insensitive
// collision checks also prevent inconsistent plans on Windows and Linux.
func ValidateAttachments(files []FileInput) (AttachmentFootprint, error) {
	var plan AttachmentFootprint
	if len(files) > MaxAttachmentFiles {
		return plan, errors.New("attachment file count exceeds limit")
	}
	var inlineBytes, streamedBytes int64
	names, dirs := map[string]bool{}, map[string]string{}
	for _, f := range files {
		parts := strings.Split(f.Path, "/")
		if f.Path == "" || len(f.Path) > MaxAttachmentPathBytes || len(parts) > MaxAttachmentDepth || strings.ContainsAny(f.Path, "\\:\x00") || strings.EqualFold(parts[0], AttachmentStageDir) {
			return plan, errors.New("unsafe attachment path")
		}
		for _, part := range parts {
			if part == "" || part == "." || part == ".." || len(part) > 255 || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
				return plan, errors.New("unsafe attachment path component")
			}
		}
		key := strings.ToLower(f.Path)
		if names[key] || dirs[key] != "" {
			return plan, errors.New("duplicate or conflicting attachment path")
		}
		names[key] = true
		for i := 1; i < len(parts); i++ {
			original := strings.Join(parts[:i], "/")
			parent := strings.ToLower(original)
			if names[parent] {
				return plan, errors.New("attachment parent is a file")
			}
			if prior := dirs[parent]; prior != "" && prior != original {
				return plan, errors.New("case-colliding attachment directories")
			}
			dirs[parent] = original
			if len(dirs) > MaxAttachmentDirectories {
				return plan, errors.New("attachment directory count exceeds limit")
			}
		}
		if f.BlobID != "" {
			if !ValidTransferID(f.BlobID) || f.Data != nil || !ValidBlob(f.Size, f.SHA256) {
				return plan, errors.New("invalid streamed attachment reference")
			}
			streamedBytes += f.Size
			if streamedBytes > MaxTransferredAttachmentBytes {
				return plan, errors.New("transferred attachment total exceeds size limit")
			}
		} else {
			if f.Size != 0 || f.SHA256 != "" {
				return plan, errors.New("inline attachments cannot declare streamed metadata")
			}
			inlineBytes += int64(len(f.Data))
			if len(f.Data) > MaxAttachmentFileBytes || inlineBytes > MaxAttachmentBytes {
				return plan, errors.New("inline attachment content exceeds size limit; upload file separately")
			}
		}
		plan.Bytes = inlineBytes + streamedBytes
	}
	plan.Entries = len(names) + len(dirs)
	return plan, nil
}

// BlobMetadata describes immutable binary bytes, never the bytes themselves.
type BlobMetadata struct {
	ID     string `json:"blob_id"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func ValidBlob(size int64, sha string) bool {
	if size < 0 || size > MaxTransferBytes || len(sha) != 64 || sha != strings.ToLower(sha) {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}

func ValidTransferID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// UploadProgress acknowledges only bytes durably committed to an immutable
// binary upload. OffsetMismatch tells a client to resume at Offset after
// the server discarded an expired partial or received an out-of-order chunk.
type UploadProgress struct {
	BlobMetadata
	Offset         int64 `json:"offset"`
	Complete       bool  `json:"complete"`
	OffsetMismatch bool  `json:"offset_mismatch,omitempty"`
}
