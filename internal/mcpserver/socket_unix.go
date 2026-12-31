//go:build unix

package mcpserver

import (
	"errors"
	"os"
	"syscall"
)

func ownedByUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st != nil && int64(st.Uid) == int64(os.Geteuid())
}

func connectionRefused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }
