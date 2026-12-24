// Package release verifies a release manifest and safely stages native Worker binaries.
package release

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/neuwcodebox/strandock/internal/config"
	"github.com/neuwcodebox/strandock/internal/protocol"
)

func payload(r protocol.Release) []byte { r.Signature = ""; b, _ := json.Marshal(r); return b }
func Sign(r protocol.Release, secret string) (protocol.Release, error) {
	k, e := base64.StdEncoding.DecodeString(secret)
	if e != nil || len(k) != ed25519.PrivateKeySize {
		return r, errors.New("invalid release signing key")
	}
	r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.PrivateKey(k), payload(r)))
	return r, nil
}
func Verify(r protocol.Release, key string) error {
	k, e := base64.StdEncoding.DecodeString(key)
	if e != nil || len(k) != ed25519.PublicKeySize {
		return errors.New("invalid pinned release public key")
	}
	sig, e := base64.StdEncoding.DecodeString(r.Signature)
	if e != nil || !ed25519.Verify(ed25519.PublicKey(k), payload(r), sig) {
		return errors.New("invalid release signature")
	}
	if r.Protocol != protocol.Version || r.OS != runtime.GOOS || r.Arch != runtime.GOARCH || r.Version == "" || !validURL(r.URL) || len(r.SHA256) != 64 {
		return errors.New("incompatible release manifest")
	}
	return nil
}
func Stage(ctx context.Context, r protocol.Release, key, dir string) (string, error) {
	return stage(ctx, r, key, dir, "", "", "")
}
func StageWorker(ctx context.Context, r protocol.Release, key, dir, server, id, token string) (string, error) {
	return stage(ctx, r, key, dir, server, id, token)
}
func stage(ctx context.Context, r protocol.Release, key, dir, server, id, token string) (string, error) {
	if e := Verify(r, key); e != nil {
		return "", e
	}
	if e := os.MkdirAll(dir, 0700); e != nil {
		return "", e
	}
	f, e := os.CreateTemp(dir, "release-")
	if e != nil {
		return "", e
	}
	n := f.Name()
	keep := false
	defer func() {
		f.Close()
		if !keep {
			os.Remove(n)
		}
	}()
	target := r.URL
	if strings.HasPrefix(target, "/v1/releases/") {
		if !config.SecureURL(server) {
			return "", errors.New("release server URL required")
		}
		target = strings.TrimRight(server, "/") + target
	}
	req, e := http.NewRequestWithContext(ctx, "GET", target, nil)
	if e != nil {
		return "", e
	}
	if server != "" && sameOrigin(server, target) && id != "" {
		req.Header.Set("X-Worker-ID", id)
		req.Header.Set("Authorization", "Bearer "+token)
	}
	cl := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := cl.Do(req)
	if e != nil {
		return "", e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("release download status %d", resp.StatusCode)
	}
	hash := sha256.New()
	count, e := io.Copy(io.MultiWriter(f, hash), io.LimitReader(resp.Body, 256<<20+1))
	if e != nil {
		return "", e
	}
	if count > 256<<20 {
		return "", errors.New("release too large")
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), r.SHA256) {
		return "", errors.New("release checksum mismatch")
	}
	if e = f.Chmod(0700); e != nil && runtime.GOOS != "windows" {
		return "", e
	}
	if e = f.Sync(); e != nil {
		return "", e
	}
	if e = f.Close(); e != nil {
		return "", e
	}
	keep = true
	return n, nil
}
func FileManifest(path, version, osName, arch, url, secret string) (protocol.Release, error) {
	f, e := os.Open(path)
	if e != nil {
		return protocol.Release{}, e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return protocol.Release{}, e
	}
	return Sign(protocol.Release{Version: version, Protocol: protocol.Version, OS: osName, Arch: arch, URL: url, SHA256: hex.EncodeToString(h.Sum(nil))}, secret)
}
func LoadDirectory(dir string) ([]protocol.Release, error) {
	if dir == "" {
		return nil, nil
	}
	b, e := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var r []protocol.Release
	e = json.Unmarshal(b, &r)
	return r, e
}

func validURL(s string) bool {
	if strings.HasPrefix(s, "/v1/releases/") {
		name := strings.TrimPrefix(s, "/v1/releases/")
		return name != "" && filepath.Base(name) == name && !strings.ContainsAny(name, "/\\?%#")
	}
	return config.SecureURL(s)
}
func sameOrigin(a, b string) bool {
	x, e := url.Parse(a)
	if e != nil {
		return false
	}
	y, e := url.Parse(b)
	return e == nil && x.Scheme == y.Scheme && strings.EqualFold(x.Host, y.Host)
}
func Newer(candidate, current string) bool {
	parse := func(s string) ([3]int, bool) {
		var a [3]int
		s = strings.TrimPrefix(s, "v")
		parts := strings.Split(s, ".")
		if len(parts) != 3 {
			return a, false
		}
		for i, x := range parts {
			n, e := strconv.Atoi(x)
			if e != nil || n < 0 {
				return a, false
			}
			a[i] = n
		}
		return a, true
	}
	x, ok := parse(candidate)
	if !ok {
		return false
	}
	y, ok := parse(current)
	if !ok {
		return current == "dev"
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}
