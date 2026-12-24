package protocol

import (
	"errors"
	"strings"
)

const (
	MaxAttachmentFiles       = 128
	MaxAttachmentDirectories = 256
	MaxAttachmentDepth       = 16
	MaxAttachmentPathBytes   = 1024
	MaxAttachmentFileBytes   = 1 << 20
	MaxAttachmentBytes       = 2 << 20
	AttachmentStageDir       = ".strandock-attachment-stage"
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
		plan.Bytes += int64(len(f.Data))
		if len(f.Data) > MaxAttachmentFileBytes || plan.Bytes > MaxAttachmentBytes {
			return plan, errors.New("attachment content exceeds size limit")
		}
	}
	plan.Entries = len(names) + len(dirs)
	return plan, nil
}
