package worker

import "golang.org/x/sys/windows"

func availableDisk(path string) (diskSpace, error) {
	root, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return diskSpace{}, err
	}
	var available uint64
	err = windows.GetDiskFreeSpaceEx(root, &available, nil, nil)
	return diskSpace{Bytes: available}, err
}
