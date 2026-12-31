//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly && !illumos

package filelock

import "os"

func tryLock(*os.File) (bool, error) { return false, ErrUnsupported }
func release(*os.File)               {}
