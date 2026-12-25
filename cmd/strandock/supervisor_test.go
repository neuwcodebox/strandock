package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/neuwcodebox/strandock/internal/release"
)

func TestPromoteVerifiedRuntimeUsesCanonicalExecutable(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "updates")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, "release-random")
	if err := os.WriteFile(stage, []byte("signed executable"), 0700); err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(pub)
	r, err := release.FileManifest(stage, "v0.1.3", runtime.GOOS, runtime.GOARCH, "/v1/releases/test", base64.StdEncoding.EncodeToString(priv))
	if err != nil {
		t.Fatal(err)
	}
	x, err := promoteInstalled(home, installed{Path: stage, Release: r}, key)
	if err != nil {
		t.Fatal(err)
	}
	name := "strandock"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if x.Path != filepath.Join(root, r.Version, name) {
		t.Fatalf("unexpected runtime executable %s", x.Path)
	}
	if err := validateInstalled(home, x, key); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal("stage must remain available until the runtime pointer is updated")
	}
	if _, err := promoteInstalled(home, x, key); err != nil {
		t.Fatal(err)
	}
	if _, err := installedPath(home, "../escape"); err == nil {
		t.Fatal("invalid version path accepted")
	}
}
