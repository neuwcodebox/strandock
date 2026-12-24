//go:build !linux && !windows

package worker

import "errors"

func availableDisk(string) (diskSpace, error) {
	return diskSpace{}, errors.New("disk free-space query unsupported")
}
