//go:build !android

package pty

import (
	"errors"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

type terminal struct {
	master        *os.File
	bulkRead      atomic.Pointer[linuxBulkReadPoll]
	bulkReadUntil atomic.Int64
	skipWaits     atomic.Uint32
	readHistory   atomic.Uint32
	blocking      bool
	closing       atomic.Uint32
	blockingIO    sync.RWMutex
}

// Shorter writes had longer completion tails with the native wait.
const linuxNativeWriteMinimum = 64 * 1024

var (
	linuxSessions        atomic.Int32 // Masters still open, including after Wait.
	blockingMasters      atomic.Int32
	linuxNativeWriteWait atomic.Bool

	linuxDisciplineWake = sync.OnceValue(func() bool {
		var uname unix.Utsname
		if unix.Uname(&uname) != nil {
			return false
		}
		return linuxDisciplineWakeRelease(unix.ByteSliceToString(uname.Release[:]))
	})
)

func linuxDisciplineWakeRelease(release string) bool {
	majorText, rest, found := strings.Cut(release, ".")
	if !found {
		return false
	}
	minorText, _, _ := strings.Cut(rest, ".")
	major, majorErr := strconv.Atoi(majorText)
	minor, minorErr := strconv.Atoi(minorText)
	// The Linux 5.4 line discipline wakes both directions during TIOCSETD.
	// Older kernels have different backport histories.
	if majorErr != nil || minorErr != nil || minor < 0 {
		return false
	}
	return major > 5 || major == 5 && minor >= 4
}

func (t *terminal) openMaster(fd int) error {
	if openBlockingMaster(fd) {
		t.blocking = true
		t.master = os.NewFile(uintptr(fd), "pty master")
		return nil
	}
	master, err := openPollableMaster(fd)
	t.master = master
	return err
}

func openBlockingMaster(fd int) bool {
	cpus, procs := runtime.NumCPU(), runtime.GOMAXPROCS(0)
	if cpus == 1 || procs == 1 {
		return false
	}
	if !linuxDisciplineWake() {
		return false
	}
	// Each blocked syscall parks an OS thread.
	const limit = 2
	for active := blockingMasters.Load(); active < limit; active = blockingMasters.Load() {
		if !blockingMasters.CompareAndSwap(active, active+1) {
			continue
		}
		if resetMasterDiscipline(fd) == nil && makeMasterBlocking(fd) == nil {
			return true
		}
		blockingMasters.Add(-1)
		return false
	}
	return false
}

func (t *terminal) masterStarted() {
	linuxSessions.Add(1)
}

func (t *terminal) discardMaster() {
	_ = t.master.Close()
	if t.blocking {
		blockingMasters.Add(-1)
	}
}

const (
	blockingOpen uint32 = iota
	blockingClosing
	blockingSlotPending
)

func (t *terminal) lockBlockingIO() bool {
	t.blockingIO.RLock()
	if t.closing.Load() != blockingOpen {
		t.unlockBlockingIO()
		return false
	}
	return true
}

func (t *terminal) unlockBlockingIO() {
	t.blockingIO.RUnlock()
	if t.closing.Load() == blockingSlotPending {
		t.retireBlockingSlot()
	}
}

func (t *terminal) retireBlockingSlot() {
	if !t.blockingIO.TryLock() {
		return
	}
	if t.closing.CompareAndSwap(blockingSlotPending, blockingClosing) {
		blockingMasters.Add(-1)
	}
	t.blockingIO.Unlock()
}

func (t *terminal) blockingError(err error) error {
	if err != nil && t.closing.Load() != blockingOpen && errors.Is(err, unix.EAGAIN) {
		return os.ErrClosed
	}
	return err
}

func (t *terminal) controlMaster(fn func(uintptr)) error {
	if t.blocking {
		if !t.lockBlockingIO() {
			return os.ErrClosed
		}
		defer t.unlockBlockingIO()
	}
	return controlFile(t.master, fn)
}

func (t *terminal) write(p []byte) (int, error) {
	if !t.blocking {
		if len(p) >= linuxNativeWriteMinimum {
			return t.writeWithNativeWait(p)
		}
		return t.master.Write(p)
	}
	if !t.lockBlockingIO() {
		return 0, os.ErrClosed
	}
	defer t.unlockBlockingIO()
	var began time.Time
	if len(p) >= linuxBulkWriteMinimum && linuxSessions.Load() >= linuxBulkFanout {
		began = time.Now()
	}
	n, err := t.master.Write(p)
	if !began.IsZero() {
		finished := time.Now()
		if finished.Sub(began) >= linuxBulkWriteStall {
			t.bulkReadUntil.Store(finished.Sub(linuxBulkClock).Nanoseconds() + int64(linuxBulkReadWindow))
		}
	}
	if n >= linuxBulkWriteMinimum && t.bulkRead.Load() == nil {
		t.bulkRead.CompareAndSwap(nil, &linuxBulkInputSeen)
	}
	return n, t.blockingError(err)
}

func (t *terminal) writeWithNativeWait(p []byte) (int, error) {
	conn, err := t.master.SyscallConn()
	if err != nil {
		return 0, err
	}
	var total int
	var writeErr error
	err = conn.Write(func(fd uintptr) bool {
		triedWait := false
		for total < len(p) {
			end := total + min(len(p)-total, 1<<30)
			n, err := unix.Write(int(fd), p[total:end])
			if err == unix.EINTR {
				continue
			}
			if n > 0 {
				total += n
			}
			if total == len(p) {
				writeErr = err
				return true
			}
			switch err {
			case unix.EAGAIN:
				if !triedWait {
					triedWait = true
					if pollMasterWrite(fd) {
						continue
					}
				}
				return false
			case nil:
				if n == 0 {
					writeErr = io.ErrUnexpectedEOF
					return true
				}
			default:
				writeErr = err
				return true
			}
		}
		return true
	})
	if err != nil {
		// These pollable masters have no deadline, so RawConn reports closure.
		writeErr = os.ErrClosed
	}
	if writeErr != nil {
		writeErr = &os.PathError{Op: "write", Path: t.master.Name(), Err: writeErr}
	}
	return total, writeErr
}

func pollMasterWrite(fd uintptr) bool {
	if !linuxNativeWriteWait.CompareAndSwap(false, true) {
		return false
	}
	fds := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
	timeout := unix.NsecToTimespec(4_000)
	n, err := unix.Ppoll(fds[:], &timeout, nil)
	linuxNativeWriteWait.Store(false)

	return err == nil && n > 0
}

func (t *terminal) close() error {
	defer linuxSessions.Add(-1)
	if !t.blocking {
		return t.master.Close()
	}
	t.closing.Store(blockingClosing)
	if watcher := t.bulkRead.Swap(&linuxBulkReadUnavailable); watcher != nil && watcher.file != nil {
		watcher.close()
	}
	if !t.blockingIO.TryLock() {
		var wakeErr error
		err := controlFile(t.master, func(fd uintptr) {
			// The flag prevents an I/O operation which has not entered the
			// kernel yet from blocking. Reapplying N_TTY wakes operations
			// already parked in the line discipline.
			wakeErr = setMasterNonblock(int(fd))
			if wakeErr == nil {
				wakeErr = resetMasterDiscipline(int(fd))
			}
		})
		if err != nil || wakeErr != nil {
			// File.Close leaves the FD live until its borrowers exit.
			// Return the slot once the last lifetime lock has been released.
			closeErr := t.master.Close()
			t.closing.Store(blockingSlotPending)
			t.retireBlockingSlot()
			return errors.Join(err, wakeErr, closeErr)
		}
		t.blockingIO.Lock()
	}
	defer t.blockingIO.Unlock()
	defer blockingMasters.Add(-1)
	return t.master.Close()
}

func setMasterNonblock(fd int) error {
	for {
		err := unix.SetNonblock(fd, true)
		if err != unix.EINTR {
			return err
		}
	}
}

func makeMasterBlocking(fd int) error {
	// The fresh master was opened with O_NONBLOCK as its only mutable
	// status flag. F_SETFL leaves the descriptor's close-on-exec flag alone.
	for {
		_, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, 0)
		if err != unix.EINTR {
			return err
		}
	}
}

func resetMasterDiscipline(fd int) error {
	for {
		err := unix.IoctlSetPointerInt(fd, unix.TIOCSETD, 0) // N_TTY is the PTY master's default.
		if err != unix.EINTR {
			return err
		}
	}
}
