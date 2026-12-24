//go:build !linux && !windows

package worker

import "errors"

func availableDisk(string) (uint64, error) {
	return 0, errors.New("disk free-space query unsupported")
}
