//go:build linux || windows

package service

import (
	"path/filepath"
	"testing"
)

func TestExclusiveRuntimeLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "worker.lock")
	first, err := InstanceLock(p)
	if err != nil {
		t.Fatal(err)
	}
	second, err := InstanceLock(p)
	if err == nil {
		second.Close()
		first.Close()
		t.Fatal("duplicate instance accepted")
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err = InstanceLock(p)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
}
