package procexit

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestWithoutLateKillDropsOnlyTheRefusedTermination(t *testing.T) {
	late := os.NewSyscallError("TerminateProcess", syscall.Errno(5))
	pipe := errors.New("pipe")
	closePipe := &os.PathError{Op: "close", Path: "|1", Err: syscall.EINVAL}
	for name, tc := range map[string]struct{ in, want error }{
		"nothing":          {nil, nil},
		"late kill":        {late, nil},
		"joined late kill": {errors.Join(late), nil},
		"kill and pipe":    {errors.Join(late, pipe), pipe},
		"finished":         {os.ErrProcessDone, nil},
		"already reaped":   {syscall.EINVAL, nil},
		"reaped and pipe":  {errors.Join(syscall.EINVAL, pipe), pipe},
		"invalid close":    {errors.Join(syscall.EINVAL, closePipe), closePipe},
		"another call":     {os.NewSyscallError("DuplicateHandle", syscall.Errno(5)), syscall.Errno(5)},
		"another refusal":  {os.NewSyscallError("TerminateProcess", syscall.Errno(6)), syscall.Errno(6)},
	} {
		got := WithoutLateKill(tc.in)
		if tc.want == nil && got != nil || tc.want != nil && !errors.Is(got, tc.want) {
			t.Errorf("%s: WithoutLateKill(%v) = %v, want %v", name, tc.in, got, tc.want)
		}
		if errors.Is(got, late.(*os.SyscallError)) {
			t.Errorf("%s: the late kill is still reported: %v", name, got)
		}
	}
}
