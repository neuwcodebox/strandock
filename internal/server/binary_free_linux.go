//go:build linux

package server

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

func transferFreeBytes(dir string) (uint64, error) {
	var stats unix.Statfs_t
	if err := unix.Statfs(dir, &stats); err != nil {
		return 0, err
	}
	return stats.Bavail * uint64(stats.Bsize), nil
}

func syncTransferDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
