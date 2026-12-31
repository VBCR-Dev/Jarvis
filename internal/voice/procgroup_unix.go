//go:build unix

package voice

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// ownWorkerGroup puts the worker in its own process group, so killing it also
// reaches what a wrapper script started.
func ownWorkerGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killWorkerGroup(cmd *exec.Cmd) error {
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
