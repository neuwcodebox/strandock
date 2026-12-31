// Package protocol defines Strandock's versioned worker and client contracts.
package protocol

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

const Version = 1
const (
	DefaultSlots          = 32
	MaxWorkerSlots        = 1024
	EmergencyCleanupSlots = 4
)
const MaxMessage = 8 << 20
const MaxCommandBytes = 5 << 20

// Codex permission presets are selected by the server operator, never by
// an execution client. Empty/native preserves the provider's own settings.
const (
	CodexPermissionsNative          = "native"
	CodexPermissionsApproveForMe    = "approve-for-me"
	CodexPermissionPresetCapability = "codex_permission_preset"
)

func SupportsCodexPermissionPreset(w Worker) bool {
	for _, p := range w.Providers {
		if p.Name == "codex" {
			for _, capability := range p.Capabilities {
				if capability == CodexPermissionPresetCapability {
					return true
				}
			}
		}
	}
	return false
}

func ID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

// ShortID identifies public objects without encoding their type or time.
// Eight random bytes fit in 13 lowercase URL-safe characters. Lowercase
// avoids case collisions on Windows workspace paths. Authentication uses ID.
func ShortID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
}

// ValidThreadID accepts both current and previously deployed workspace names.
func ValidThreadID(id string) bool {
	if len(id) == 32 {
		b, err := hex.DecodeString(id)
		return err == nil && len(b) == 16
	}
	if len(id) != 13 || id != strings.ToLower(id) {
		return false
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	b, err := enc.DecodeString(strings.ToUpper(id))
	return err == nil && len(b) == 8 && strings.ToLower(enc.EncodeToString(b)) == id
}

type Provider struct {
	// Server-selected policy for new executions; not a worker configuration value.
	PermissionPreset string   `json:"permission_preset,omitempty"`
	Name             string   `json:"name"`
	Version          string   `json:"version,omitempty"`
	Ready            bool     `json:"ready"`
	Reason           string   `json:"reason,omitempty"`
	Models           []Model  `json:"models,omitempty"`
	DefaultModel     string   `json:"default_model,omitempty"`
	DefaultEffort    string   `json:"default_effort,omitempty"`
	Capabilities     []string `json:"capabilities,omitempty"`
}
type Model struct {
	ResolvedID string   `json:"resolved_id,omitempty"`
	ID         string   `json:"id"`
	Name       string   `json:"name,omitempty"`
	Efforts    []string `json:"efforts,omitempty"`
}
type Worker struct {
	ShortThreadIDs           bool       `json:"short_thread_ids,omitempty"`
	ID                       string     `json:"id"`
	FileTransfer             bool       `json:"file_transfer,omitempty"`
	Name                     string     `json:"name"`
	Description              string     `json:"description"`
	OS                       string     `json:"os"`
	Arch                     string     `json:"arch"`
	Version                  string     `json:"version"`
	Slots                    int        `json:"slots"`
	Running                  int        `json:"running"`
	Providers                []Provider `json:"providers"`
	SeenAt                   time.Time  `json:"seen_at"`
	Online                   bool       `json:"online"`
	Draining                 bool       `json:"draining"`
	StorageBytes             int64      `json:"storage_bytes,omitempty"`
	ProgressHistoryTruncated bool       `json:"progress_history_truncated,omitempty"`
	EventStorageBlocked      bool       `json:"event_storage_blocked,omitempty"`
	Reason                   string     `json:"reason,omitempty"`
}
type FileInput struct {
	Path   string `json:"path"`
	Data   []byte `json:"data"`
	BlobID string `json:"blob_id,omitempty"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}
type Start struct {
	Persistent   bool        `json:"persistent,omitempty"`
	Files        []FileInput `json:"files,omitempty"`
	WorkerID     string      `json:"worker_id"`
	Provider     string      `json:"provider"`
	Prompt       string      `json:"prompt"`
	Model        string      `json:"model,omitempty"`
	Effort       string      `json:"reasoning_effort,omitempty"`
	RequestID    string      `json:"request_id"`
	Notify       string      `json:"notification_target_id,omitempty"`
	OfflineUntil *time.Time  `json:"offline_until,omitempty"`
}
type Control struct {
	Persistent        *bool           `json:"persistent,omitempty"`
	FilePath          string          `json:"file_path,omitempty"`
	ArtifactMode      string          `json:"artifact_mode,omitempty"`
	ThreadID          string          `json:"thread_id"`
	RequestID         string          `json:"request_id"`
	ExecutionID       string          `json:"execution_id,omitempty"`
	TurnID            string          `json:"turn_id,omitempty"`
	Prompt            string          `json:"prompt,omitempty"`
	Model             string          `json:"model,omitempty"`
	Effort            string          `json:"reasoning_effort,omitempty"`
	Notify            string          `json:"notification_target_id,omitempty"`
	QuestionID        string          `json:"question_id,omitempty"`
	Answer            json.RawMessage `json:"answer,omitempty"`
	Scope             string          `json:"scope,omitempty"`
	AllowMissingFiles bool            `json:"allow_missing_files,omitempty"`
}
type Question struct {
	ReviewURL   string          `json:"review_url,omitempty"`
	ID          string          `json:"id"`
	ExecutionID string          `json:"execution_id"`
	TurnID      string          `json:"turn_id,omitempty"`
	Kind        string          `json:"kind"` // question or approval
	Method      string          `json:"method"`
	Params      json.RawMessage `json:"params"`
}
type Thread struct {
	CodexPermissions string     `json:"codex_permissions,omitempty"`
	Persistent       bool       `json:"persistent,omitempty"`
	ID               string     `json:"id"`
	WorkerID         string     `json:"worker_id"`
	Provider         string     `json:"provider"`
	NativeID         string     `json:"native_id,omitempty"`
	Title            string     `json:"title"`
	Model            string     `json:"model,omitempty"`
	Effort           string     `json:"reasoning_effort,omitempty"`
	State            string     `json:"state"`
	ExecutionID      string     `json:"execution_id"`
	TurnID           string     `json:"turn_id,omitempty"`
	Result           string     `json:"result,omitempty"`
	Reason           string     `json:"reason,omitempty"`
	Background       bool       `json:"background_active,omitempty"`
	FilesAvailable   bool       `json:"files_available"`
	Questions        []Question `json:"questions,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}
type Execution struct {
	WorkerID  string    `json:"worker_id"`
	ID        string    `json:"id"`
	ThreadID  string    `json:"thread_id"`
	State     string    `json:"state"`
	Notify    string    `json:"notification_target_id,omitempty"`
	Result    string    `json:"result,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}
type Command struct {
	Recovery    bool        `json:"recovery,omitempty"`
	Files       []FileInput `json:"files,omitempty"`
	ID          string      `json:"id"`
	Thread      Thread      `json:"thread"`
	Kind        string      `json:"kind"`
	ExecutionID string      `json:"execution_id"`
	Prompt      string      `json:"prompt,omitempty"`
	Control     Control     `json:"control,omitempty"`
	ExpiresAt   *time.Time  `json:"expires_at,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
	Delivered   bool        `json:"delivered"`
	Dispatched  bool        `json:"dispatched,omitempty"`
}
type Event struct {
	ID          string          `json:"id"`
	Cursor      int64           `json:"cursor,omitempty"`
	WorkerID    string          `json:"worker_id"`
	ThreadID    string          `json:"thread_id,omitempty"`
	ExecutionID string          `json:"execution_id,omitempty"`
	TurnID      string          `json:"turn_id,omitempty"`
	Type        string          `json:"type"`
	At          time.Time       `json:"at"`
	Data        json.RawMessage `json:"data,omitempty"`
}

func NewEvent(w, t, e, turn, kind string, data any) Event {
	v, _ := json.Marshal(data)
	return Event{ID: ID(), WorkerID: w, ThreadID: t, ExecutionID: e, TurnID: turn, Type: kind, At: time.Now().UTC(), Data: v}
}

type Poll struct {
	Protocol    int      `json:"protocol"`
	Worker      Worker   `json:"worker"`
	Events      []Event  `json:"events,omitempty"`
	CommandAcks []string `json:"command_acks,omitempty"`
}
type Reply struct {
	EventStorageBlocked bool      `json:"event_storage_blocked,omitempty"`
	Protocol            int       `json:"protocol"`
	Commands            []Command `json:"commands,omitempty"`
	EventAcks           []string  `json:"event_acks,omitempty"`
	CommandAcks         []string  `json:"command_acks,omitempty"`
	Release             *Release  `json:"release,omitempty"`
}
type Release struct {
	Version   string `json:"version"`
	Protocol  int    `json:"protocol"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Signature string `json:"signature"`
}
type Registration struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Description string `json:"description"`
}
type Credentials struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

func Active(s string) bool {
	switch s {
	case "queued", "starting", "running", "recovering", "retry_wait", "waiting_input", "waiting_approval", "background_active", "interrupting":
		return true
	}
	return false
}
