//go:build !ios

package pty

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// Concurrent bulk writes on pollable masters contend in the Darwin tty
// driver. Admit one native write at a time, then let Go wait for readiness.
var darwinWriteEntry = make(chan struct{}, 1)
var darwinShortWriteEntry = make(chan struct{})

type writeGrant uint8

const (
	writeGrantFIFO writeGrant = iota
	writeGrantShortHandoff
	writeGrantAfterShortHandoff
)

// Only the current write permit holder accesses darwinWriteGrant.
var darwinWriteGrant writeGrant

type writeStop struct {
	closed chan struct{}
}

var closedWriteStop writeStop

func (t *terminal) write(p []byte) (int, error) {
	if selected := t.selected; selected != nil {
		return selected.write(p)
	}
	if len(p) <= 64 || darwinPollableMasters.Load() < 2 {
		return t.master.Write(p)
	}
	return t.writePollable(p)
}

func (t *terminal) writePollable(p []byte) (int, error) {
	conn, err := t.master.SyscallConn()
	if err != nil {
		return 0, err
	}
	short := len(p) <= 256
	total := 0
	var writeErr error
	if err := conn.Write(func(fd uintptr) bool {
		for total < len(p) {
			if !t.acquireWriteEntry(short) {
				writeErr = os.ErrClosed
				return true
			}
			limit := 1 << 30
			if darwinWriteGrant == writeGrantAfterShortHandoff {
				// Shorten the grant that can delay the next interactive request.
				limit = 512
			}
			n, err := unix.Write(int(fd), p[total:total+min(len(p)-total, limit)])
			releaseWriteEntry()
			if n > 0 {
				total += n
			}
			switch err {
			case unix.EINTR:
				continue
			case unix.EAGAIN:
				return false
			case nil:
				if n != 0 {
					continue
				}
				writeErr = io.ErrShortWrite
				return true
			default:
				writeErr = err
				return true
			}
		}
		return true
	}); err != nil {
		// RawConn reports poller shutdown outside the callback.
		writeErr = os.ErrClosed
	}
	if writeErr != nil {
		writeErr = &os.PathError{Op: "write", Path: t.master.Name(), Err: writeErr}
	}
	return total, writeErr
}

func (t *terminal) acquireWriteEntry(short bool) bool {
	select {
	case darwinWriteEntry <- struct{}{}:
	default:
		stop := t.openWriteStop()
		if stop == &closedWriteStop {
			return false
		}
		if short {
			select {
			case <-stop.closed:
				return false
			case darwinWriteEntry <- struct{}{}:
			case darwinShortWriteEntry <- struct{}{}:
				darwinWriteGrant = writeGrantShortHandoff
			}
		} else {
			select {
			case <-stop.closed:
				return false
			case darwinWriteEntry <- struct{}{}:
			}
		}
	}
	if t.writeWake.Load() == &closedWriteStop {
		releaseWriteEntry()
		return false
	}
	return true
}

func releaseWriteEntry() {
	if darwinWriteGrant == writeGrantShortHandoff {

		darwinWriteGrant = writeGrantAfterShortHandoff
	} else {
		if darwinWriteGrant == writeGrantAfterShortHandoff {
			darwinWriteGrant = writeGrantFIFO
		}
		select {
		case <-darwinShortWriteEntry:
			// The short writer takes ownership of the occupied permit.
			return
		default:
		}
	}
	<-darwinWriteEntry
}

func (t *terminal) openWriteStop() *writeStop {
	stop := t.writeWake.Load()
	if stop == nil {
		created := &writeStop{closed: make(chan struct{})}
		if t.writeWake.CompareAndSwap(nil, created) {
			return created
		}
		stop = t.writeWake.Load()
	}
	return stop
}

func (t *terminal) closePollableMaster() error {
	defer darwinPollableMasters.Add(-1)
	// RawConn holds a file reference while its callback waits for a permit.
	if stop := t.writeWake.Swap(&closedWriteStop); stop != nil && stop != &closedWriteStop {
		close(stop.closed)
	}
	return t.master.Close()
}

func (s *selectMaster) write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.acquire() {
		return 0, os.ErrClosed
	}
	defer s.io.RUnlock()

	total := 0
	var writeErr error
	for total < len(p) {
		if s.closing.Load() {
			writeErr = os.ErrClosed
			break
		}
		n, err := unix.Write(int(s.fd), p[total:total+min(len(p)-total, 1<<30)])
		if n > 0 {
			total += n
		}
		switch err {
		case unix.EINTR:
			continue
		case unix.EAGAIN:
			writeErr = waitSelect(int(s.fd), s.wake[0], true)
		case nil:
			if n == 0 {
				writeErr = io.ErrShortWrite
			}
		default:
			writeErr = err
		}
		if writeErr != nil {
			break
		}
	}
	if writeErr != nil {
		writeErr = &os.PathError{Op: "write", Path: selectMasterName, Err: writeErr}
	}
	return total, writeErr
}

func closeWakePipe(wake [2]int) {
	_ = unix.Close(wake[0])
	if wake[1] >= 0 {
		_ = unix.Close(wake[1])
	}
}

func signalWakePipe(wake *[2]int) error {
	// Leave the wake byte unread so both directions observe it.
	var b [1]byte
	_, err := unix.Write(wake[1], b[:])
	for err == unix.EINTR {
		_, err = unix.Write(wake[1], b[:])
	}
	if err != nil {
		// Closing the writer also makes the reader ready.
		err = errors.Join(err, unix.Close(wake[1]))
		wake[1] = -1
	}
	return err
}
