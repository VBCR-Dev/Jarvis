package evidence

import (
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"time"
)

// Processes started by other goroutines must not keep the staged verifier open
// for writing, or it cannot be executed.
func TestStagedVerifierRunsWhileOtherProcessesStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts")
	}
	raw := append([]byte("#!/bin/sh\nexit 0\n"), make([]byte, 4<<20)...)
	stop := make(chan struct{})
	var starters sync.WaitGroup
	for range 4 {
		starters.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("/bin/sh", "-c", ":").Run()
				}
			}
		})
	}
	defer starters.Wait()
	defer close(stop)
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		path, discard, err := stagePinnedVerifier(raw, "")
		if err != nil {
			t.Fatal(err)
		}
		err = exec.Command(path).Run()
		discard()
		if err != nil {
			t.Fatal(err)
		}
	}
}
