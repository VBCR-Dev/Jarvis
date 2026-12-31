//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// processTree is a command inside a Windows job object. Everything the command
// starts joins the job, so stopping the job stops the tree, which exec's own
// cancel (it kills the direct child only) does not. The job also ends with its
// last handle, so nothing outlives a `dev` that is itself killed.
//
// The job does not permit breakaway: a child that asks to leave it fails to
// start instead of escaping. Nothing in the test plan asks.
type processTree struct {
	cmd *exec.Cmd

	mu      sync.Mutex // exec may cancel while adopt or release runs
	job     windows.Handle
	adopted bool
	stopped bool
}

// ownTree prepares cmd, which has not started, to be stopped as a tree. The
// command starts suspended, so it cannot start a child before it is in the job.
func ownTree(cmd *exec.Cmd) (*processTree, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create a job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("limit the job object: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	return &processTree{cmd: cmd, job: job}, nil
}

// adopt puts the started, still suspended command in the job and lets it run.
// On an error the command has not run and the caller must kill it.
func (t *processTree) adopt() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return errors.New("stopped before it ran")
	}
	pid := uint32(t.cmd.Process.Pid)
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return fmt.Errorf("open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(t.job, process); err != nil {
		return fmt.Errorf("put process %d in its job object: %w", pid, err)
	}
	t.adopted = true
	return resumeProcess(pid)
}

// resumeProcess resumes a process created suspended, which has one thread. os
// closes that thread's handle, so the thread is looked up by its owner.
func resumeProcess(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("list threads: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	resumed := false
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return fmt.Errorf("open the main thread of process %d: %w", pid, err)
		}
		_, err = windows.ResumeThread(thread)
		_ = windows.CloseHandle(thread)
		if err != nil {
			return fmt.Errorf("resume process %d: %w", pid, err)
		}
		resumed = true
	}
	if !resumed {
		return fmt.Errorf("resume process %d: its main thread was not found", pid)
	}
	return nil
}

func (t *processTree) stop() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
	if !t.adopted {
		return t.cmd.Process.Kill()
	}
	if t.job == 0 {
		return os.ErrProcessDone
	}
	return windows.TerminateJobObject(t.job, 1)
}

// release stops whatever is left of the tree once the command is done, which
// is usually nothing, and gives the job object back.
func (t *processTree) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return
	}
	_ = windows.TerminateJobObject(t.job, 1)
	_ = windows.CloseHandle(t.job)
	t.job = 0
}

// processes lists what is in the job, one a line. Only program names are read:
// arguments can carry secrets.
func (t *processTree) processes() (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return "", errors.New("the job is closed")
	}
	// JOBOBJECT_BASIC_PROCESS_ID_LIST with room for more than a step ever has.
	var list struct {
		assigned, listed uint32
		pids             [4096]uintptr
	}
	if err := windows.QueryInformationJobObject(t.job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&list)), uint32(unsafe.Sizeof(list)), nil); err != nil {
		return "", fmt.Errorf("list the job's processes: %w", err)
	}
	ours := map[uint32]bool{}
	for _, pid := range list.pids[:min(int(list.listed), len(list.pids))] {
		ours[uint32(pid)] = true
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return "", fmt.Errorf("list processes: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	var b strings.Builder
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if !ours[entry.ProcessID] {
			continue
		}
		fmt.Fprintf(&b, "%s (pid %d, parent %d%s)\n", windows.UTF16ToString(entry.ExeFile[:]), entry.ProcessID, entry.ParentProcessID, processTimes(entry.ProcessID))
	}
	return b.String(), nil
}

// processTimes describes a process's age and the CPU time it has used, which
// tells a process that is working from one that is stuck.
func processTimes(pid uint32) string {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(process)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &created, &exited, &kernel, &user); err != nil {
		return ""
	}
	// Kernel and user times are durations in 100 ns units, not dates.
	ticks := func(f windows.Filetime) time.Duration {
		return time.Duration(uint64(f.HighDateTime)<<32|uint64(f.LowDateTime)) * 100
	}
	return fmt.Sprintf(", age %s, CPU %s", time.Since(time.Unix(0, created.Nanoseconds())).Round(time.Second), (ticks(kernel) + ticks(user)).Round(10*time.Millisecond))
}
