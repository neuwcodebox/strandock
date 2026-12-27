//go:build windows

package server

import "golang.org/x/sys/windows"

func transferFreeBytes(dir string) (uint64, error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free uint64
	err = windows.GetDiskFreeSpaceEx(path, &free, nil, nil)
	return free, err
}

func syncTransferDirectory(string) error { return nil }
