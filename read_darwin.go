//go:build !ios

package pty

import (
	"io"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

type terminal struct {
	writeWake   atomic.Pointer[writeStop]
	master      *os.File
	selected    *selectMaster
	skipRetries atomic.Uint32
	recentShort atomic.Bool
}

const shortReply = 64

var missedShortReads atomic.Int32

func waitForMissedShortReply(fd int) bool {
	if fd >= selectFDLimit || missedShortReads.Load() != 1 {
		return false
	}
	var readable unix.FdSet
	readable.Set(fd)
	timeout := unix.Timeval{Usec: 500}
	n, err := unix.Select(fd+1, &readable, nil, nil, &timeout)
	return err == nil && n > 0
}

func (t *terminal) observeRead(n int, previousShort bool) {
	if n > 0 && (n <= shortReply) != previousShort {
		t.recentShort.Store(n <= shortReply)
	}
}

func (t *terminal) read(p []byte) (int, error) {
	selected := t.selected
	if selected != nil {
		selected.readMu.Lock()
		defer selected.readMu.Unlock()
		if !selected.acquire() {
			return 0, os.ErrClosed
		}
		defer selected.io.RUnlock()
	}
	const quantum = 1024
	if len(p) == 0 {
		if selected != nil {
			return 0, nil
		}
		return t.master.Read(p)
	}
	previousShort := t.recentShort.Load()

	short := len(p) <= shortReply || previousShort
	retry := short
	retries := 0
	if retry {
		if skip := t.skipRetries.Load(); skip != 0 {
			t.skipRetries.CompareAndSwap(skip, skip-1)
			retry = false
		} else {
			// Park promptly in Go's poller when a reply is still pending.
			retries = 2
			if selected != nil {
				// Catch short replies before entering a direct select wait.
				retries = 24
			}
		}
	}
	drain := len(p) >= 4*quantum
	waitOnMiss := short && selected == nil
	if !retry && !drain && selected == nil && !waitOnMiss {
		n, err := t.master.Read(p)
		t.observeRead(n, previousShort)
		return n, err
	}

	// XNU exposes about 1 KiB of output per read under load. Drain full
	// reads into the caller's buffer while data is ready.
	p = p[:min(len(p), 64*1024)]
	total := 0
	counted := false
	var parkedAt time.Time
	var readErr error
	read := func(fd uintptr) bool {
		if selected != nil && selected.closing.Load() {
			readErr = os.ErrClosed
			return true
		}
		for total < len(p) {
			n, err := unix.Read(int(fd), p[total:])
			switch err {
			case unix.EINTR:
				continue
			case unix.EAGAIN:
				if total != 0 {
					return true
				}
				if retries != 0 {
					retries--
					continue
				}
				if retry && parkedAt.IsZero() {
					parkedAt = time.Now()
				}
				if selected != nil {
					if readErr = waitSelect(int(fd), selected.wake[0], false); readErr != nil {
						return true
					}
					continue
				}

				if waitOnMiss && !counted {
					counted = true
					if missedShortReads.Add(1) == 1 && waitForMissedShortReply(int(fd)) {
						continue
					}
				}
				return false
			case nil:
				if n == 0 {
					readErr = io.EOF
					return true
				}
				total += n
				if !drain || n < quantum {
					return true
				}
			default:
				readErr = err
				return true
			}
		}
		return true
	}
	if selected != nil {
		read(uintptr(selected.fd))
	} else {
		conn, err := t.master.SyscallConn()
		if err != nil {
			return 0, err
		}
		if err := conn.Read(read); err != nil {
			readErr = os.ErrClosed
		}
	}
	// Brief retries can catch a reply before the poller parks this goroutine.
	// A long wait indicates that retries would waste syscalls on this PTY.
	if total != 0 && !parkedAt.IsZero() && time.Since(parkedAt) >= 50*time.Microsecond {
		t.skipRetries.Store(16)
	}
	if readErr != nil && readErr != io.EOF {
		if readErr == unix.EIO {
			readErr = io.EOF
		} else {
			name := selectMasterName
			if selected == nil {
				name = t.master.Name()
			}
			readErr = &os.PathError{Op: "read", Path: name, Err: readErr}
		}
	}
	t.observeRead(total, previousShort)
	if counted {
		missedShortReads.Add(-1)
	}
	return total, readErr
}
