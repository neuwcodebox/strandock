//go:build !linux && !windows

package service

import (
	"errors"
	"os"
)

func lockFile(*os.File) error { return errors.New("unsupported platform") }
