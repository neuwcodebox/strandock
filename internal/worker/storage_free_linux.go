package worker

import "golang.org/x/sys/unix"

func availableDisk(path string) (diskSpace, error) {
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		return diskSpace{}, err
	}
	return diskSpace{Bytes: s.Bavail * uint64(s.Bsize), Inodes: s.Ffree, HasInodes: s.Files != 0}, nil
}
