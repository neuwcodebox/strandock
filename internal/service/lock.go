package service

import (
	"errors"
	"os"
)

// InstanceLock prevents a second local runtime from claiming the same command journal.
// The OS releases the file lock if the process exits unexpectedly.
func InstanceLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lockFile(f); err != nil {
		_ = f.Close()
		return nil, errors.New("another instance owns this state directory, or file locking is unavailable")
	}
	return f, nil
}
