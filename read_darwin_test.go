//go:build !ios

package pty

import (
	"errors"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestRuntimePollCloseWithOpenSlave(t *testing.T) {
	pt, closeMaster := newPollablePair(t)
	before := missedShortReads.Load()
	done := make(chan error, 1)
	go func() {
		var buf [1]byte
		_, err := pt.read(buf[:])
		done <- err
	}()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for missedShortReads.Load() != before+1 {
		select {
		case err := <-done:
			t.Fatalf("Read returned before Close with an open slave: %v", err)
		case <-timer.C:
			t.Fatal("Read did not enter the runtime-polled path")
		default:
			runtime.Gosched()
		}
	}

	closed := make(chan error, 1)
	go func() { closed <- closeMaster() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-timer.C:
		t.Fatal("Close did not complete with an open slave")
	}
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrClosed) {
			t.Errorf("Read after Close = %v, want os.ErrClosed", err)
		}
	case <-timer.C:
		t.Fatal("Read stayed blocked after Close")
	}
	if active := missedShortReads.Load(); active != before {
		t.Errorf("in-flight short reads after Close = %d, want %d", active, before)
	}
}
