//go:build !android

package pty

import (
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

type blockingBulkReadResult struct {
	n    int
	byte byte
	err  error
}

func readBlockingBulkFixture(t *terminal, done chan<- blockingBulkReadResult) {
	var data [linuxBulkReadMinimum]byte
	n, err := t.read(data[:])
	done <- blockingBulkReadResult{n, data[0], err}
}

func waitForBlockingBulkPoll(t *testing.T) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	var buffer [32 << 10]byte
	for {
		dump := buffer[:runtime.Stack(buffer[:], true)]
		for stack := range bytes.SplitSeq(dump, []byte("\n\n")) {
			header, frames, _ := bytes.Cut(stack, []byte("\n"))
			if bytes.Contains(header, []byte("[IO wait]")) &&
				bytes.Contains(frames, []byte("readBlockingBulkFixture(")) {
				return
			}
		}
		select {
		case <-deadline:
			t.Fatal("the blocking bulk read never waited in Go netpoll")
		default:
			runtime.Gosched()
		}
	}
}

func blockingBulkResult(t *testing.T, result <-chan blockingBulkReadResult) blockingBulkReadResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("the blocking bulk read did not return")
		return blockingBulkReadResult{}
	}
}

func TestBlockingBulkReadPollReadAndClose(t *testing.T) {
	master, slave, err := openPair()
	if err != nil {
		t.Fatal(err)
	}
	slaveFile := os.NewFile(uintptr(slave), "blocking bulk test slave")
	defer func() { _ = slaveFile.Close() }()
	pty := new(terminal)
	if err := pty.openMaster(master); err != nil {
		t.Fatal(err)
	}
	pty.masterStarted()
	closeMaster := sync.OnceValue(pty.close)
	defer func() { _ = closeMaster() }()
	if !pty.blocking {
		t.Skip("blocking master unavailable")
	}
	if _, err := term.MakeRaw(slave); err != nil {
		t.Fatal(err)
	}
	var data [linuxBulkReadMinimum]byte
	payload := bytes.Repeat([]byte{'a'}, len(data))
	if n, err := unix.Write(slave, payload); n != len(payload) || err != nil {
		t.Fatalf("quiet slave write = %d, %v", n, err)
	}
	if n, err := pty.read(data[:]); n != len(payload) || err != nil || !bytes.Equal(data[:], payload) {
		t.Fatalf("quiet bulk read = %d, %v", n, err)
	}
	if pty.bulkRead.Load() != nil {
		t.Fatal("quiet read allocated a watcher")
	}

	linuxSessions.Add(linuxBulkFanout - 1)
	defer linuxSessions.Add(1 - linuxBulkFanout)
	if n, err := unix.Write(slave, payload); n != len(payload) || err != nil {
		t.Fatalf("output-only slave write = %d, %v", n, err)
	}
	if n, err := pty.read(data[:]); n != len(payload) || err != nil || !bytes.Equal(data[:], payload) {
		t.Fatalf("output-only read = %d, %v", n, err)
	}
	if pty.bulkRead.Load() != nil {
		t.Fatal("output-only read allocated a watcher")
	}
	input := bytes.Repeat([]byte{'i'}, linuxBulkWriteMinimum)
	drained := make(chan error, 1)
	go func() {
		got := make([]byte, len(input))
		if _, err := io.ReadFull(slaveFile, got); err != nil {
			drained <- err
		} else if !bytes.Equal(input, got) {
			drained <- errors.New("bulk input payload changed")
		} else {
			drained <- nil
		}
	}()
	if n, err := pty.write(input); n != len(input) || err != nil {
		t.Fatalf("bulk master write = %d, %v", n, err)
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("bulk input did not reach the slave")
	}
	if pty.bulkRead.Load() != &linuxBulkInputSeen {
		t.Fatal("bulk input should record eligibility without allocating a watcher")
	}
	pty.bulkReadUntil.Store(time.Since(linuxBulkClock).Nanoseconds() + int64(time.Minute))
	if n, err := unix.Write(slave, payload); n != len(payload) || err != nil {
		t.Fatalf("bulk slave write = %d, %v", n, err)
	}
	if n, err := pty.read(data[:]); n != len(payload) || err != nil || !bytes.Equal(data[:], payload) {
		t.Fatalf("first bulk read = %d, %v", n, err)
	}
	if pty.bulkRead.Load() != &linuxBulkReadEligible {
		t.Fatal("first eligible read should prove bulk without allocating a watcher")
	}
	done := make(chan blockingBulkReadResult, 1)
	go readBlockingBulkFixture(pty, done)
	waitForBlockingBulkPoll(t)
	flags, err := unix.FcntlInt(uintptr(master), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_NONBLOCK != 0 {
		t.Fatalf("actual master flags = %#x, %v, want blocking", flags, err)
	}
	if _, err := unix.Write(slave, []byte{'b'}); err != nil {
		t.Fatal(err)
	}
	if got := blockingBulkResult(t, done); got.n != 1 || got.byte != 'b' || got.err != nil {
		t.Fatalf("read on readiness = %+v", got)
	}

	go readBlockingBulkFixture(pty, done)
	waitForBlockingBulkPoll(t)
	if err := closeMaster(); err != nil {
		t.Fatal(err)
	}
	if got := blockingBulkResult(t, done); got.n != 0 || !errors.Is(got.err, os.ErrClosed) {
		t.Fatalf("pending read after Close = %+v", got)
	}
	if linuxBulkWatchInUse.Load() {
		t.Fatal("Close did not release the watcher")
	}
}

func TestBlockingBulkReadPollFailedWake(t *testing.T) {
	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fds[1]) }()
	reader := os.NewFile(uintptr(fds[0]), "blocking bulk test pipe")
	term := &terminal{master: reader, blocking: true}
	term.bulkRead.Store(&linuxBulkReadEligible)
	term.bulkReadUntil.Store(time.Since(linuxBulkClock).Nanoseconds() + int64(time.Minute))
	base := blockingMasters.Load()
	blockingMasters.Add(1)
	term.masterStarted()
	linuxSessions.Add(linuxBulkFanout - 1)
	defer linuxSessions.Add(1 - linuxBulkFanout)
	closeMaster := sync.OnceValue(term.close)
	defer func() { _ = closeMaster() }()

	entered := make(chan struct{})
	borrow := make(chan struct{})
	release := sync.OnceFunc(func() { close(borrow) })
	defer release()
	controlDone := make(chan error, 1)
	go func() {
		controlDone <- term.controlMaster(func(uintptr) {
			close(entered)
			<-borrow
		})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("could not borrow the existing descriptor")
	}
	done := make(chan blockingBulkReadResult, 1)
	go readBlockingBulkFixture(term, done)
	waitForBlockingBulkPoll(t)
	closed := make(chan error, 1)
	go func() { closed <- closeMaster() }()
	select {
	case err := <-closed:
		if !errors.Is(err, unix.ENOTTY) {
			t.Fatalf("close wake = %v, want ENOTTY", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close waited for the original descriptor after the wake failed")
	}
	if got := blockingBulkResult(t, done); got.n != 0 || !errors.Is(got.err, os.ErrClosed) {
		t.Fatalf("waiting read after failed wake = %+v", got)
	}
	if _, err := unix.FcntlInt(uintptr(fds[0]), unix.F_GETFL, 0); err != nil {
		t.Fatalf("borrowed descriptor closed early: %v", err)
	}
	if used := blockingMasters.Load(); used != base+1 {
		t.Fatalf("borrowed slot count = %d, want %d", used, base+1)
	}
	release()
	select {
	case err := <-controlDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("borrowed control did not return")
	}
	if used := blockingMasters.Load(); used != base {
		t.Fatalf("final slot count = %d, want %d", used, base)
	}
}
