//go:build unix

package main

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// processTree is a command in its own process group: see ownProcessGroup.
type processTree struct{ cmd *exec.Cmd }

// ownTree prepares cmd, which has not started, to be stopped as a tree.
func ownTree(cmd *exec.Cmd) (*processTree, error) {
	ownProcessGroup(cmd)
	return &processTree{cmd}, nil
}

// adopt has nothing to do: the group exists as soon as the command does.
func (t *processTree) adopt() error { return nil }

func (t *processTree) stop() error { return cancelProcessGroup(t.cmd) }

// killGrace is how long what is left of a group may take to end on SIGTERM
// before it is killed.
const killGrace = 2 * time.Second

// release stops whatever is left of the group once the command is done, which
// is usually nothing. exec kills a command that outstays WaitDelay, but not
// what it started, so a process that ignores SIGTERM is killed here.
func (t *processTree) release() {
	if t.cmd.Process == nil {
		return
	}
	group := -t.cmd.Process.Pid
	signal := syscall.SIGTERM
	for deadline := time.Now().Add(killGrace); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if syscall.Kill(group, signal) != nil {
			return // no such group: everything in it has ended
		}
		signal = 0 // asked once; from here on only look
	}
	_ = syscall.Kill(group, syscall.SIGKILL)
}

// processes lists the command, its group and its descendants, one a line. Only
// program names are read: arguments can carry secrets.
func (t *processTree) processes() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=", "-o", "ppid=", "-o", "pgid=", "-o", "etime=", "-o", "time=", "-o", "comm=")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	type process struct {
		pid, ppid, pgid int
		text            string
	}
	var all []process
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 6 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		pgid, err3 := strconv.Atoi(f[2])
		if errors.Join(err1, err2, err3) != nil {
			continue
		}
		all = append(all, process{pid, ppid, pgid, strings.Join(f[5:], " ") + " (pid " + f[0] + ", parent " + f[1] + ", age " + f[3] + ", CPU " + f[4] + ")"})
	}
	root := t.cmd.Process.Pid
	ours := map[int]bool{root: true}
	for grew := true; grew; {
		grew = false
		for _, p := range all {
			if !ours[p.pid] && (p.pgid == root || ours[p.ppid]) {
				ours[p.pid], grew = true, true
			}
		}
	}
	var b strings.Builder
	for _, p := range all {
		if ours[p.pid] {
			b.WriteString(p.text + "\n")
		}
	}
	return b.String(), nil
}
