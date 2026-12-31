package app

import (
	"errors"
	"os"
	"syscall"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// closeBroker retires the native broker and reports only what went wrong.
//
// Close kills the broker and then waits for it to be reaped. When the broker is
// already exiting by itself, Windows refuses that kill with ACCESS_DENIED where
// a Unix kill succeeds or finds no process, and the client passes the refusal
// on. When the broker has been waited for already, the kill finds a process
// that Go let go of, which it reports as EINVAL on Windows and as a finished
// process elsewhere. Close has returned, so the process is gone and neither is
// a failure to stop it.
func closeBroker(c *computer.Client) error { return withoutLateKill(c.Close()) }

// withoutLateKill drops a kill that came too late from the error of a process
// that has since been waited for, and keeps everything else.
func withoutLateKill(err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, e := range joined.Unwrap() {
			kept = append(kept, withoutLateKill(e))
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
	if err == error(syscall.EINVAL) {
		return nil
	}
	return err
}
