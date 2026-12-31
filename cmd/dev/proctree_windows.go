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
)

// cmd/dev imports the standard library only: `go run ./cmd/dev bootstrap` is
// the first command on a new checkout, before any module has been downloaded,
// and may be offline. The calls package syscall lacks are bound here instead of
// taken from golang.org/x/sys/windows. Windows loads kernel32.dll from its
// system directory whatever the search path is.
var (
	kernel32                      = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObject           = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject   = kernel32.NewProc("SetInformationJobObject")
	procQueryInformationJobObject = kernel32.NewProc("QueryInformationJobObject")
	procAssignProcessToJobObject  = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject        = kernel32.NewProc("TerminateJobObject")
	procThread32First             = kernel32.NewProc("Thread32First")
	procThread32Next              = kernel32.NewProc("Thread32Next")
	procOpenThread                = kernel32.NewProc("OpenThread")
	procResumeThread              = kernel32.NewProc("ResumeThread")
)

const (
	createSuspended              = 0x4    // CREATE_SUSPENDED
	processSetQuota              = 0x100  // PROCESS_SET_QUOTA
	processQueryLimited          = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
	threadSuspendResume          = 0x2    // THREAD_SUSPEND_RESUME
	jobBasicProcessIDList        = 3      // JobObjectBasicProcessIdList
	jobExtendedLimitInformation  = 9      // JobObjectExtendedLimitInformation
	jobObjectLimitKillOnJobClose = 0x2000 // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	resumeThreadFailed           = 1<<32 - 1
)

// jobExtendedLimits is JOBOBJECT_EXTENDED_LIMIT_INFORMATION.
type jobExtendedLimits struct {
	perProcessUserTime, perJobUserTime int64
	limitFlags                         uint32
	minWorkingSet, maxWorkingSet       uintptr
	activeProcesses                    uint32
	affinity                           uintptr
	priorityClass, schedulingClass     uint32
	_                                  [8 - unsafe.Sizeof(uintptr(0))]byte // C aligns what follows to 8 bytes on 32-bit too
	io                                 [6]uint64                           // IO_COUNTERS
	processMemory, jobMemory           uintptr
	peakProcessMemory, peakJobMemory   uintptr
}

// threadEntry is THREADENTRY32.
type threadEntry struct {
	size, usage, threadID, ownerProcessID uint32
	basePriority, deltaPriority           int32
	flags                                 uint32
}

// callBool calls a function that returns a BOOL, zero for failure. The caller
// must convert pointers to uintptr in the call itself, as for LazyProc.Call.
//
//go:uintptrescapes
func callBool(proc *syscall.LazyProc, args ...uintptr) error {
	if ok, _, err := proc.Call(args...); uint32(ok) == 0 {
		return err
	}
	return nil
}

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
	job     syscall.Handle
	adopted bool
	stopped bool
}

// ownTree prepares cmd, which has not started, to be stopped as a tree. The
// command starts suspended, so it cannot start a child before it is in the job.
func ownTree(cmd *exec.Cmd) (*processTree, error) {
	handle, _, err := procCreateJobObject.Call(0, 0)
	if handle == 0 {
		return nil, fmt.Errorf("create a job object: %w", err)
	}
	job := syscall.Handle(handle)
	info := jobExtendedLimits{limitFlags: jobObjectLimitKillOnJobClose}
	if err := callBool(procSetInformationJobObject, uintptr(job), jobExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info)); err != nil {
		_ = syscall.CloseHandle(job)
		return nil, fmt.Errorf("limit the job object: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createSuspended}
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
	process, err := syscall.OpenProcess(processSetQuota|syscall.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return fmt.Errorf("open process %d: %w", pid, err)
	}
	defer syscall.CloseHandle(process)
	if err := callBool(procAssignProcessToJobObject, uintptr(t.job), uintptr(process)); err != nil {
		return fmt.Errorf("put process %d in its job object: %w", pid, err)
	}
	t.adopted = true
	return resumeProcess(pid)
}

// resumeProcess resumes a process created suspended, which has one thread. os
// closes that thread's handle, so the thread is looked up by its owner.
func resumeProcess(pid uint32) error {
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("list threads: %w", err)
	}
	defer syscall.CloseHandle(snapshot)
	resumed := false
	entry := threadEntry{size: uint32(unsafe.Sizeof(threadEntry{}))}
	for next := procThread32First; callBool(next, uintptr(snapshot), uintptr(unsafe.Pointer(&entry))) == nil; next = procThread32Next {
		if entry.ownerProcessID != pid {
			continue
		}
		thread, _, err := procOpenThread.Call(threadSuspendResume, 0, uintptr(entry.threadID))
		if thread == 0 {
			return fmt.Errorf("open the main thread of process %d: %w", pid, err)
		}
		suspended, _, err := procResumeThread.Call(thread)
		_ = syscall.CloseHandle(syscall.Handle(thread))
		if uint32(suspended) == resumeThreadFailed {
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
	return callBool(procTerminateJobObject, uintptr(t.job), 1)
}

// release stops whatever is left of the tree once the command is done, which
// is usually nothing, and gives the job object back.
func (t *processTree) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return
	}
	_ = callBool(procTerminateJobObject, uintptr(t.job), 1)
	_ = syscall.CloseHandle(t.job)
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
	if err := callBool(procQueryInformationJobObject, uintptr(t.job), jobBasicProcessIDList, uintptr(unsafe.Pointer(&list)), unsafe.Sizeof(list), 0); err != nil {
		return "", fmt.Errorf("list the job's processes: %w", err)
	}
	ours := map[uint32]bool{}
	for _, pid := range list.pids[:min(int(list.listed), len(list.pids))] {
		ours[uint32(pid)] = true
	}
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return "", fmt.Errorf("list processes: %w", err)
	}
	defer syscall.CloseHandle(snapshot)
	var b strings.Builder
	entry := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	for err = syscall.Process32First(snapshot, &entry); err == nil; err = syscall.Process32Next(snapshot, &entry) {
		if !ours[entry.ProcessID] {
			continue
		}
		fmt.Fprintf(&b, "%s (pid %d, parent %d%s)\n", syscall.UTF16ToString(entry.ExeFile[:]), entry.ProcessID, entry.ParentProcessID, processTimes(entry.ProcessID))
	}
	return b.String(), nil
}

// processTimes describes a process's age and the CPU time it has used, which
// tells a process that is working from one that is stuck.
func processTimes(pid uint32) string {
	process, err := syscall.OpenProcess(processQueryLimited, false, pid)
	if err != nil {
		return ""
	}
	defer syscall.CloseHandle(process)
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(process, &created, &exited, &kernel, &user); err != nil {
		return ""
	}
	// Kernel and user times are durations in 100 ns units, not dates.
	ticks := func(f syscall.Filetime) time.Duration {
		return time.Duration(uint64(f.HighDateTime)<<32|uint64(f.LowDateTime)) * 100
	}
	return fmt.Sprintf(", age %s, CPU %s", time.Since(time.Unix(0, created.Nanoseconds())).Round(time.Second), (ticks(kernel) + ticks(user)).Round(10*time.Millisecond))
}
