package release

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSignedRelease(t *testing.T) {
	pub, private, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	key := base64.StdEncoding.EncodeToString(pub)
	secret := base64.StdEncoding.EncodeToString(private)
	dir := t.TempDir()
	p := filepath.Join(dir, "worker")
	if e = os.WriteFile(p, []byte("release"), 0600); e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("release")) }))
	defer srv.Close()
	manifest, e := FileManifest(p, "1.2.3", runtime.GOOS, runtime.GOARCH, srv.URL, secret)
	if e != nil {
		t.Fatal(e)
	}
	dst, e := Stage(context.Background(), manifest, key, dir)
	if e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(dst)
	if e != nil || string(b) != "release" {
		t.Fatal("staged file", e)
	}
	tampered := manifest
	tampered.Version = "1.2.4"
	if Verify(tampered, key) == nil {
		t.Fatal("forged version accepted")
	}
	if Newer("1.2.3", "1.2.4") || !Newer("1.2.4", "v1.2.3") {
		t.Fatal("version comparison")
	}
}
