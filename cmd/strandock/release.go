package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/neuwcodebox/strandock/internal/release"
)

func releaseCmd(args []string) error {
	if groupHelp(args, releaseHelp) {
		return nil
	}
	switch args[0] {
	case "keygen":
		if err := parseFlags(newFlags("release keygen"), args[1:], "Generate an Ed25519 key pair. Store the private key securely.", "release keygen"); err != nil {
			return err
		}
		pub, priv, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return e
		}
		fmt.Println("public:", base64.StdEncoding.EncodeToString(pub))
		fmt.Println("private:", base64.StdEncoding.EncodeToString(priv))
		return nil
	case "public-key":
		if err := parseFlags(newFlags("release public-key"), args[1:], "Print only the base64 public key for STRANDOCK_SIGNING_KEY.", "release public-key"); err != nil {
			return err
		}
		pub, err := signingPublicKey(os.Getenv("STRANDOCK_SIGNING_KEY"))
		if err != nil {
			return err
		}
		fmt.Println(pub)
		return nil
	case "manifest":
		f := newFlags("release manifest")
		path := f.String("file", "", "binary path (required)")
		v := f.String("version", "", "release version (required)")
		osName := f.String("os", "", "target OS (required)")
		arch := f.String("arch", "", "target architecture (required)")
		u := f.String("url", "", "binary URL (required)")
		if e := parseFlags(f, args[1:], "Sign one release binary's manifest using STRANDOCK_SIGNING_KEY; output JSON.", "release manifest --file strandock --version v0.1.0 --os linux --arch amd64 --url /v1/releases/strandock-linux-amd64"); e != nil {
			return e
		}
		for _, field := range []struct {
			name  string
			value *string
		}{
			{"file", path}, {"version", v}, {"os", osName}, {"arch", arch}, {"url", u},
		} {
			if strings.TrimSpace(*field.value) == "" {
				return fmt.Errorf("--%s is required", field.name)
			}
		}
		if _, e := signingPublicKey(os.Getenv("STRANDOCK_SIGNING_KEY")); e != nil {
			return e
		}
		r, e := release.FileManifest(*path, *v, *osName, *arch, *u, os.Getenv("STRANDOCK_SIGNING_KEY"))
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(r)
	default:
		return unknownCommand(" release", args[0])
	}
}

func signingPublicKey(key string) (string, error) {
	priv, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("STRANDOCK_SIGNING_KEY must be a base64 Ed25519 private key")
	}
	derived := ed25519.NewKeyFromSeed(priv[:ed25519.SeedSize])
	if subtle.ConstantTimeCompare(derived, priv) != 1 {
		return "", errors.New("STRANDOCK_SIGNING_KEY contains an inconsistent Ed25519 key pair")
	}
	return base64.StdEncoding.EncodeToString(derived.Public().(ed25519.PublicKey)), nil
}
