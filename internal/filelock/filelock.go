// Package filelock is a cross-process exclusive lock on a file, for the state
// files under .local that the workbench, an agent's daemon and the command line
// read, change and write back.
package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ErrUnsupported is returned on a platform with no lock this package knows.
var ErrUnsupported = errors.New("no cross-process file lock on this platform")

const pollInterval = 5 * time.Millisecond

// Lock takes the exclusive lock at path, creating the file and its private
// directory when needed, and waits for it until ctx ends. The kernel drops the
// lock when its holder exits. The file is never removed: two processes could
// otherwise hold locks on two files of the same name.
func Lock(ctx context.Context, path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		held, err := tryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if held {
			return func() {
				release(f)
				_ = f.Close()
			}, nil
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
