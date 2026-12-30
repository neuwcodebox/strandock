// Package config owns local Worker settings; credentials never leave this file except over authenticated TLS.
package config

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

const RestartRequest = "restart-request"

type Provider struct {
	Binary    string `json:"binary"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	CodexHome string `json:"codex_home,omitempty"`
}
type Worker struct {
	Server           string              `json:"server"`
	ID               string              `json:"id"`
	Token            string              `json:"token"`
	Name             string              `json:"name"`
	Description      string              `json:"description"`
	Slots            int                 `json:"slots"`
	WorkspaceRoot    string              `json:"workspace_root"`
	CapacityBytes    int64               `json:"capacity_bytes"`
	RetentionDays    int                 `json:"retention_days"`
	Providers        map[string]Provider `json:"providers"`
	ReleasePublicKey string              `json:"release_public_key,omitempty"`
	AutoUpdate       bool                `json:"auto_update"`
}

func Dir() (string, error) {
	if p := os.Getenv("STRANDOCK_HOME"); p != "" {
		return filepath.Abs(p)
	}
	p, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(p, "strandock"), nil
}
func Defaults(dir string) Worker {
	return Worker{Slots: protocol.DefaultSlots, CapacityBytes: 20 << 30, RetentionDays: 30, WorkspaceRoot: filepath.Join(dir, "workspaces"), Providers: map[string]Provider{"codex": {Binary: "codex"}}, AutoUpdate: true}
}
func Load(dir string) (Worker, error) {
	w := Defaults(dir)
	b, err := os.ReadFile(filepath.Join(dir, "worker.json"))
	if err != nil {
		return w, err
	}
	if err = json.Unmarshal(b, &w); err != nil {
		return w, err
	}
	return w, w.Validate()
}
func (w Worker) Validate() error {
	if !SecureURL(w.Server) {
		return errors.New("server must use HTTPS (HTTP allowed only on loopback)")
	}
	if w.ID == "" || w.Token == "" || w.Name == "" || len(w.Name) > 80 || w.Description == "" || len(w.Description) > 1000 || w.Slots <= 0 || w.Slots > protocol.MaxWorkerSlots || w.CapacityBytes <= 0 || w.RetentionDays <= 0 || !filepath.IsAbs(w.WorkspaceRoot) {
		return errors.New("invalid/incomplete worker configuration")
	}
	for name, provider := range w.Providers {
		if provider.CodexHome != "" && (name != "codex" || !filepath.IsAbs(provider.CodexHome)) {
			return errors.New("codex_home must be an absolute directory for the Codex provider")
		}
	}
	return nil
}
func Save(dir string, w Worker) error {
	if err := w.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "worker-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, filepath.Join(dir, "worker.json"))
}
func SecureURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	return u.Hostname() == "localhost" || net.ParseIP(u.Hostname()) != nil && net.ParseIP(u.Hostname()).IsLoopback()
}
