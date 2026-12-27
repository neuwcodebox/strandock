//go:build !linux && !windows

package server

import "errors"

func transferFreeBytes(string) (uint64, error) {
	return 0, errors.New("free space query unavailable")
}

func syncTransferDirectory(string) error { return nil }
