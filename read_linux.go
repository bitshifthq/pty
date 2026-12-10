//go:build !android

package pty

import (
	"io"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	linuxShortReply     = 64
	linuxWaitLimit      = 2
	linuxBulkRead       = uint32(2)
	linuxShortAfterBulk = linuxBulkRead + 4
)

type linuxWaitKind uint8

const (
	linuxWaitBrief linuxWaitKind = iota
	linuxWaitShort
	linuxWaitBuffered
	linuxWaitRepeatedBuffered
)

var (
	linuxNativeWaits             = make(chan struct{}, linuxWaitLimit)
	linuxShortReaders            atomic.Int32
	linuxBusyNativeWait          atomic.Bool
	linuxLastContendedBufferedFD atomic.Uintptr // fd + 1, or zero before the first contender
)

func (t *terminal) read(p []byte) (int, error) {
	if t.blocking {
		if !t.lockBlockingIO() {
			return 0, os.ErrClosed
		}
		defer t.unlockBlockingIO()
		if len(p) >= linuxBulkReadMinimum && linuxSessions.Load() >= linuxBulkFanout {
			if state := t.bulkRead.Load(); state != nil && t.bulkWriteBackpressured() {
				return t.readBlockingBulk(p, state)
			}
		}
		n, err := t.master.Read(p)
		return n, t.blockingError(err)
	}
	live := linuxSessions.Load()
	if live > linuxWaitLimit {
		if len(p) > 0 && len(p) <= linuxShortReply && runtime.NumCPU() > 1 && runtime.GOMAXPROCS(0) > 1 {
			return t.readShortReply(p)
		}
		if len(p) > linuxShortReply {
			return t.readBufferedReply(p)
		}
		return t.master.Read(p)
	}

	if live == 0 || len(p) == 0 || runtime.NumCPU() == 1 {
		return t.master.Read(p)
	}
	history := t.readHistory.Load()
	previousShort := history != 0 && history != linuxBulkRead
	useWait := len(p) <= linuxShortReply || previousShort
	if useWait {
		if skip := t.skipWaits.Load(); skip != 0 {
			t.skipWaits.CompareAndSwap(skip, skip-1)
			useWait = false
		}
	}
	var n int
	var err error
	if useWait {
		n, err = t.readWithNativeWait(p, linuxWaitBrief)
	} else {
		n, err = t.master.Read(p)
	}
	t.observeReadHistory(history, n)
	return n, err
}

func (t *terminal) readBufferedReply(p []byte) (int, error) {
	history := t.readHistory.Load()
	var n int
	var err error
	if (history < linuxBulkRead || history >= linuxShortAfterBulk) &&
		runtime.NumCPU() > 1 && runtime.GOMAXPROCS(0) > 1 {
		n, err = t.readWithNativeWait(p, linuxWaitBuffered)
	} else {
		n, err = t.master.Read(p)
	}
	t.observeReadHistory(history, n)
	return n, err
}

func (t *terminal) observeReadHistory(history uint32, n int) {
	switch {
	case n > linuxShortReply && history != linuxBulkRead:
		t.readHistory.CompareAndSwap(history, linuxBulkRead)
	case n > 0 && n <= linuxShortReply:

		if history == 0 || (history >= linuxBulkRead && history < linuxShortAfterBulk) {
			t.readHistory.CompareAndSwap(history, history+1)
		}
	}
}

func (t *terminal) readShortReply(p []byte) (int, error) {
	active := linuxShortReaders.Add(1)
	defer linuxShortReaders.Add(-1)
	if active != 1 {
		return t.master.Read(p)
	}
	return t.readWithNativeWait(p, linuxWaitShort)
}

func (t *terminal) readWithNativeWait(p []byte, wait linuxWaitKind) (int, error) {
	conn, err := t.master.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var readErr error
	triedWait, counted := false, false
	err = conn.Read(func(fd uintptr) bool {
		for {
			n, readErr = unix.Read(int(fd), p)
			switch readErr {
			case unix.EINTR:
				continue
			case unix.EAGAIN:
				if !triedWait {
					triedWait = true
					if wait == linuxWaitBuffered {
						counted = true
						if active := linuxShortReaders.Add(1); active != 1 {
							if active < 3 {
								return false
							}
							// Repeated activity on one descriptor can outlast idle reservations.
							if linuxLastContendedBufferedFD.Load() != fd+1 {
								linuxLastContendedBufferedFD.Store(fd + 1)
								return false
							}
							wait = linuxWaitRepeatedBuffered
						}
					}
					ready, timedOut := t.waitForShortReply(fd, wait)
					if ready {
						continue
					}
					if counted && timedOut {
						// A buffered reader that used its native wait can park
						// without blocking admission for another session.
						linuxShortReaders.Add(-1)
						counted = false
					}
				}
				return false
			default:
				return true
			}
		}
	})
	if counted {
		linuxShortReaders.Add(-1)
	}
	if err != nil {
		// As on Darwin, RawConn reports the poller's file-closing error
		// directly. The master has no deadline.
		readErr = os.ErrClosed
	}
	if readErr != nil {

		if readErr == unix.EIO {
			return 0, io.EOF
		}
		return 0, &os.PathError{Op: "read", Path: t.master.Name(), Err: readErr}
	}
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (t *terminal) waitForShortReply(fd uintptr, wait linuxWaitKind) (ready, timedOut bool) {
	if wait != linuxWaitBrief {
		if !linuxBusyNativeWait.CompareAndSwap(false, true) {
			return false, false
		}
		defer linuxBusyNativeWait.Store(false)
		if wait == linuxWaitRepeatedBuffered {
			// The hint only names this call's live descriptor.
			if linuxLastContendedBufferedFD.Load() != fd+1 {
				return false, false
			}
		} else if linuxShortReaders.Load() != 1 {
			return false, false
		}
		events, err := pollMasterRead(fd, 300_000)
		return err == nil && events > 0, err == nil && events == 0
	}
	if linuxSessions.Load() > linuxWaitLimit {
		return false, false
	}
	select {
	case linuxNativeWaits <- struct{}{}:
	default:
		return false, false
	}
	// Querying the processor count takes the runtime scheduler lock. Do it
	// only after a read miss and once native-wait admission succeeds.
	if runtime.GOMAXPROCS(0) <= 1 {
		<-linuxNativeWaits
		return false, false
	}
	// A brief scheduler-aware wait can catch an interactive reply before
	// a separate runtime poller wake-up. A timeout gives the poller the
	// next few reads, so long waits and idle sessions quickly park there.
	events, err := pollMasterRead(fd, 4_000)
	<-linuxNativeWaits
	timedOut = err == nil && events == 0
	if timedOut {
		t.skipWaits.Store(16)
	}
	return err == nil && events > 0, timedOut
}

func pollMasterRead(fd uintptr, timeoutNS int64) (int, error) {
	fds := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	timeout := unix.NsecToTimespec(timeoutNS)
	return unix.Ppoll(fds[:], &timeout, nil)
}

const (
	linuxBulkReadMinimum  = 1024
	linuxBulkWriteMinimum = 16 * 1024
	linuxBulkFanout       = 16
	linuxBulkWriteStall   = 200 * time.Microsecond
	linuxBulkReadWindow   = time.Millisecond
)

type linuxBulkReadPoll struct {
	file *os.File
	conn syscall.RawConn
}

// A blocking master records bulk input first, then becomes eligible after
// reading bulk output. Opening and closing publish through the same slot.
var (
	linuxBulkInputSeen       linuxBulkReadPoll
	linuxBulkReadEligible    linuxBulkReadPoll
	linuxBulkReadOpening     linuxBulkReadPoll
	linuxBulkReadUnavailable linuxBulkReadPoll
	linuxBulkWatchInUse      atomic.Bool
	linuxBulkClock           = time.Now()
)

func (t *terminal) bulkWriteBackpressured() bool {
	until := t.bulkReadUntil.Load()
	return until != 0 && time.Since(linuxBulkClock).Nanoseconds() < until
}

func (t *terminal) readBlockingBulk(p []byte, watcher *linuxBulkReadPoll) (int, error) {
	if watcher == &linuxBulkReadEligible {
		watcher = t.startBulkReadPoll()
	}
	if watcher.conn != nil {
		if err := watcher.conn.Read(bulkReadReady); err != nil && t.closing.Load() != blockingOpen {
			return 0, os.ErrClosed
		}
	}
	n, err := t.master.Read(p)
	if n > linuxShortReply && watcher == &linuxBulkInputSeen {
		t.bulkRead.CompareAndSwap(watcher, &linuxBulkReadEligible)
	}
	return n, t.blockingError(err)
}

// A read borrows the original descriptor while opening the watcher. Close
// replaces the watcher slot before it waits for the descriptor's borrowers.
func (t *terminal) startBulkReadPoll() *linuxBulkReadPoll {
	if !t.bulkRead.CompareAndSwap(&linuxBulkReadEligible, &linuxBulkReadOpening) {
		return t.bulkRead.Load()
	}
	watcher := &linuxBulkReadUnavailable
	if linuxBulkWatchInUse.CompareAndSwap(false, true) {
		if opened := t.openBulkReadPoll(); opened != nil {
			watcher = opened
		} else {
			linuxBulkWatchInUse.Store(false)
		}
	}
	if t.bulkRead.CompareAndSwap(&linuxBulkReadOpening, watcher) {
		return watcher
	}
	if watcher.file != nil {
		watcher.close()
	}
	return &linuxBulkReadUnavailable
}

func (p *linuxBulkReadPoll) close() {
	_ = p.file.Close()
	linuxBulkWatchInUse.Store(false)
}

func (t *terminal) openBulkReadPoll() *linuxBulkReadPoll {
	fd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return nil
	}
	if err := setMasterNonblock(fd); err != nil {
		_ = unix.Close(fd)
		return nil
	}
	var addErr error
	if err := controlFile(t.master, func(master uintptr) {
		addErr = unix.EpollCtl(fd, unix.EPOLL_CTL_ADD, int(master), &unix.EpollEvent{Events: unix.EPOLLIN})
	}); err != nil || addErr != nil {
		_ = unix.Close(fd)
		return nil
	}
	file, err := openPollableMaster(fd)
	if err != nil {
		return nil
	}
	conn, err := file.SyscallConn()
	if err != nil {
		_ = file.Close()
		return nil
	}
	return &linuxBulkReadPoll{file: file, conn: conn}
}

func bulkReadReady(fd uintptr) bool {
	var events [1]unix.EpollEvent
	for {
		n, err := unix.EpollWait(int(fd), events[:], 0)
		if err != unix.EINTR {
			// Use the original blocking read if the watcher reports an error.
			return n > 0 || err != nil
		}
	}
}
