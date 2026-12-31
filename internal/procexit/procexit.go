// Package procexit tells a kill that came too late from one that failed.
package procexit

import (
	"errors"
	"os"
	"syscall"
)

// WithoutLateKill drops a kill that came too late from the error of a process
// that has since been waited for, and keeps everything else.
//
// When a process is already exiting by itself, Windows refuses to kill it with
// ACCESS_DENIED where a Unix kill succeeds or finds no process. When it has
// been waited for already, the kill finds a process that Go let go of, which it
// reports as EINVAL on Windows and as a finished process elsewhere. The caller
// has seen the process go, so none of these is a failure to stop it.
func WithoutLateKill(err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, e := range joined.Unwrap() {
			kept = append(kept, WithoutLateKill(e))
		}
		return errors.Join(kept...)
	}
	const errorAccessDenied = syscall.Errno(5) // ERROR_ACCESS_DENIED; elsewhere no call has this name
	var call *os.SyscallError
	if errors.As(err, &call) && call.Syscall == "TerminateProcess" && call.Err == errorAccessDenied {
		return nil
	}
	// Only the kill answers with the bare number: a failed pipe close names its
	// call and its file.
	if err == error(syscall.EINVAL) || err == os.ErrProcessDone {
		return nil
	}
	return err
}
