//go:build !ios

package pty

import (
	"errors"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

const selectFDLimit = len(unix.FdSet{}.Bits) * 32
const selectMasterName = "pty master"

// A direct wait parks an OS thread. Limit it to one master per process.
var selectMasterOpen atomic.Bool

var darwinPollableMasters atomic.Int32

type selectMaster struct {
	fd      int32 // Direct descriptors are below selectFDLimit.
	closing atomic.Bool
	wake    [2]int
	io      sync.RWMutex
	readMu  sync.Mutex
	writeMu sync.Mutex
}

func (t *terminal) openMaster(fd int) error {
	if fd < selectFDLimit && runtime.NumCPU() > 1 && runtime.GOMAXPROCS(0) > 1 {
		if selected := openSelectMaster(fd); selected != nil {
			t.selected = selected
			// openPair supplies a nonblocking master. Keeping it outside
			// Go's poller avoids the read filter that slows XNU PTY input.
			return nil
		}
	}
	master, err := openPollableMaster(fd)
	t.master = master
	return err
}

func openSelectMaster(fd int) *selectMaster {
	if !selectMasterOpen.CompareAndSwap(false, true) {
		return nil
	}
	wake, err := openSelectWake()
	if err != nil {
		selectMasterOpen.Store(false)
		return nil
	}
	return &selectMaster{fd: int32(fd), wake: wake}
}

func openSelectWake() ([2]int, error) {
	var wake [2]int
	syscall.ForkLock.RLock()
	err := unix.Pipe(wake[:])
	if err == nil {
		for _, fd := range wake {
			unix.CloseOnExec(fd)
		}
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return wake, err
	}
	if wake[0] >= selectFDLimit {
		closeWakePipe(wake)
		return wake, unix.EINVAL
	}
	return wake, nil
}

func (s *selectMaster) release() {
	closeWakePipe(s.wake)
	selectMasterOpen.Store(false)
}

func (t *terminal) masterStarted() {
	if t.selected == nil {
		darwinPollableMasters.Add(1)
	}
}

func (t *terminal) discardMaster() {
	if selected := t.selected; selected != nil {
		_ = unix.Close(int(selected.fd))
		selected.release()
		return
	}
	_ = t.master.Close()
}

func (s *selectMaster) acquire() bool {
	s.io.RLock()
	if s.closing.Load() {
		s.io.RUnlock()
		return false
	}
	return true
}

func (t *terminal) controlMaster(fn func(uintptr)) error {
	if selected := t.selected; selected != nil {
		if !selected.acquire() {
			return os.ErrClosed
		}
		defer selected.io.RUnlock()
		fn(uintptr(selected.fd))
		return nil
	}
	return controlFile(t.master, fn)
}

func waitSelect(fd, wake int, writing bool) error {
	for {
		var readable unix.FdSet
		var writeSet *unix.FdSet
		readable.Set(wake)
		if writing {
			var writable unix.FdSet
			writable.Set(fd)
			writeSet = &writable
		} else {
			readable.Set(fd)
		}
		_, err := unix.Select(max(fd, wake)+1, &readable, writeSet, nil, nil)
		if err == unix.EINTR {
			continue
		}
		if err == nil && readable.IsSet(wake) {
			return os.ErrClosed
		}
		return err
	}
}

func (t *terminal) close() error {
	selected := t.selected
	if selected == nil {
		return t.closePollableMaster()
	}
	selected.closing.Store(true)
	var wakeErr error
	if !selected.io.TryLock() {
		wakeErr = signalWakePipe(&selected.wake)
		selected.io.Lock()
	}
	defer selected.io.Unlock()
	defer selected.release()
	if err := unix.Close(int(selected.fd)); err != nil {
		return errors.Join(wakeErr, &os.PathError{Op: "close", Path: selectMasterName, Err: err})
	}
	return errors.Join(wakeErr)
}
