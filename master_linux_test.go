//go:build !android

package pty

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLinuxDisciplineWakeRelease(t *testing.T) {
	for _, test := range []struct {
		release string
		want    bool
	}{
		{"4.13.0-16-generic", false},
		{"4.19.0-21-amd64", false},
		{"5.3.18", false},
		{"5.4.0-26-generic", true},
		{"5.10.0-32-amd64", true},
		{"6.1.0-50-amd64", true},
		{"7.0.0-44-generic", true},
		{"7.invalid", false},
		{"7.-1", false},
		{"", false},
	} {
		if got := linuxDisciplineWakeRelease(test.release); got != test.want {
			t.Errorf("kernel %q: wake support = %t, want %t", test.release, got, test.want)
		}
	}
}

func TestBlockingMasterCapacity(t *testing.T) {
	if !linuxDisciplineWake() {
		t.Skip("host lacks the Linux blocking wakeup")
	}
	cpus, procs := runtime.NumCPU(), runtime.GOMAXPROCS(0)
	want := 0
	if cpus >= 2 && procs >= 2 {
		want = 2
	}
	for i := range 4 {
		master, slave, err := openPair()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(slave) }()
		pt := new(terminal)
		if err := pt.openMaster(master); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pt.discardMaster)
		if i == 0 && want > 0 && !pt.blocking {
			t.Skip("blocking setup unavailable on this PTY")
		}
		if pt.blocking != (i < want) {
			t.Errorf("master %d: blocking = %v with %d CPUs and %d Go processors, want %v", i+1, pt.blocking, cpus, procs, i < want)
		}
		flags, err := unix.FcntlInt(uintptr(master), unix.F_GETFL, 0)
		if err != nil || (flags&unix.O_NONBLOCK == 0) != pt.blocking {
			t.Errorf("master %d: status flags = %#x, %v, blocking = %v", i+1, flags, err, pt.blocking)
		}
		flags, err = unix.FcntlInt(uintptr(master), unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Errorf("master %d: descriptor flags = %#x, %v, want close-on-exec", i+1, flags, err)
		}
	}
}

func TestBlockingWakeFailureRecoversSlot(t *testing.T) {
	// A pipe supports the flag update but rejects the terminal wake ioctl.
	var pipe [2]int
	if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(pipe[1]) }()
	master := os.NewFile(uintptr(pipe[0]), "wake failure fixture")
	defer func() { _ = master.Close() }()
	pt := &terminal{master: master, blocking: true}
	entered := make(chan struct{})
	borrow := make(chan struct{})
	release := sync.OnceFunc(func() { close(borrow) })
	defer release()
	controlDone := make(chan error, 1)
	go func() {
		controlDone <- pt.controlMaster(func(uintptr) {
			close(entered)
			<-borrow
		})
	}()
	deadline := time.After(3 * time.Second)
	select {
	case <-entered:
	case <-deadline:
		t.Fatal("the descriptor was never borrowed")
	}

	baseline := blockingMasters.Load()
	blockingMasters.Add(1)
	pt.masterStarted()
	closeDone := make(chan error, 1)
	go func() { closeDone <- pt.close() }()
	select {
	case err := <-closeDone:
		if !errors.Is(err, unix.ENOTTY) {
			t.Fatalf("close after wake failure = %v, want ENOTTY", err)
		}
	case <-deadline:
		t.Fatal("close waited after the wake failed")
	}
	if _, err := unix.FcntlInt(uintptr(pipe[0]), unix.F_GETFL, 0); err != nil {
		t.Fatalf("descriptor closed while borrowed: %v", err)
	}
	if used := blockingMasters.Load(); used != baseline+1 {
		t.Fatalf("active slots while borrowed = %d, want %d", used, baseline+1)
	}
	lateDone := make(chan [3]error, 1)
	go func() {
		_, readErr := pt.read(nil)
		_, writeErr := pt.write(nil)
		resizeErr := pt.resize(Size{Cols: 80, Rows: 24})
		lateDone <- [3]error{readErr, writeErr, resizeErr}
	}()
	select {
	case errs := <-lateDone:
		for i, err := range errs {
			if !errors.Is(err, os.ErrClosed) {
				t.Errorf("late operation %d returned %v, want os.ErrClosed", i, err)
			}
		}
	case <-deadline:
		t.Fatal("late I/O waited for the existing borrower")
	}

	release()
	select {
	case err := <-controlDone:
		if err != nil {
			t.Fatalf("borrowed control returned %v", err)
		}
	case <-deadline:
		t.Fatal("the borrower did not return")
	}
	if used := blockingMasters.Load(); used != baseline {
		t.Fatalf("active slots after the borrower returned = %d, want %d", used, baseline)
	}
	// The pipe writer signals POLLERR after the read endpoint closes,
	// independently of whether its descriptor number has been reused.
	writer := []unix.PollFd{{Fd: int32(pipe[1])}}
	n, err := unix.Poll(writer, 0)
	for err == unix.EINTR {
		n, err = unix.Poll(writer, 0)
	}
	if n != 1 || err != nil || writer[0].Revents&unix.POLLERR == 0 {
		t.Fatalf("read endpoint stayed open after the borrower returned: poll = %d, %v", n, err)
	}
}

func TestCancelPollableShortRead(t *testing.T) {
	if runtime.NumCPU() < 2 || runtime.GOMAXPROCS(0) < 2 {
		t.Skip("speculative wait needs multiple CPUs and Go processors")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	startIdle := func(t *testing.T, ctx context.Context) *Session {
		t.Helper()
		s, err := Start(ctx, exe, []string{"-test.run=^TestChildProcess$", "--", "idle"}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
		return s
	}
	// Two occupied masters exhaust the direct slots.
	for range 2 {
		startIdle(t, ctx)
	}
	t.Run("short", func(t *testing.T) {
		checkCancelPollableRead(t, ctx, startIdle, 1)
	})
	t.Run("buffered", func(t *testing.T) {
		checkCancelPollableRead(t, ctx, startIdle, 16*1024)
	})
}

func TestBriefNativeWaitRequiresMultipleProcessors(t *testing.T) {
	procs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(procs)
	var pipe [2]int
	if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(pipe[0]) }()
	defer func() { _ = unix.Close(pipe[1]) }()
	if _, err := unix.Write(pipe[1], []byte{'x'}); err != nil {
		t.Fatal(err)
	}
	var pt terminal
	ready, timedOut := pt.waitForShortReply(uintptr(pipe[0]), linuxWaitBrief)
	if ready || timedOut {
		t.Fatalf("native wait reported ready=%v, timedOut=%v with one Go processor", ready, timedOut)
	}
	if pending := len(linuxNativeWaits); pending != 0 {
		t.Fatalf("native-wait permits still in use: %d", pending)
	}
}

func checkCancelPollableRead(t *testing.T, ctx context.Context, startIdle func(*testing.T, context.Context) *Session, bufferSize int) {
	t.Helper()
	targetCtx, cancelTarget := context.WithCancel(ctx)
	defer cancelTarget()
	s := startIdle(t, targetCtx)
	if s.term.blocking {
		t.Fatal("expected a runtime-polled master")
	}
	var ready [7]byte
	var reader io.Reader = s
	if bufferSize > 1 {
		reader = bufio.NewReaderSize(s, bufferSize)
	}
	if _, err := io.ReadFull(reader, ready[:]); err != nil || string(ready[:]) != "ready\r\n" {
		t.Fatalf("child readiness = %q, %v", ready, err)
	}

	readDone := make(chan error, 1)
	go readCancellationFixture(s, bufferSize, readDone)
	for !cancellationReadParked() {
		select {
		case err := <-readDone:
			t.Fatalf("short read ended before cancellation: %v", err)
		case <-ctx.Done():
			t.Fatal("short read never parked in the runtime poller")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancelTarget()
	select {
	case err := <-readDone:
		if err != io.EOF && !errors.Is(err, os.ErrClosed) {
			t.Fatalf("canceled short read: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("cancellation did not unblock the short read")
	}
	if active := linuxShortReaders.Load(); active != 0 {
		t.Fatalf("active short readers after cancellation = %d", active)
	}
	state, _ := s.Wait()
	if state == nil || state.Pid() != s.PID() || state.Success() {
		t.Fatalf("canceled child state = %v", state)
	}
}

func readCancellationFixture(s *Session, size int, done chan<- error) {
	_, err := s.Read(make([]byte, size))
	done <- err
}

func cancellationReadParked() bool {
	// Admission can end before the goroutine is done waiting for I/O.
	var stacks [32 << 10]byte
	n := runtime.Stack(stacks[:], true)
	for goroutine := range bytes.SplitSeq(stacks[:n], []byte("\n\n")) {
		header, frames, _ := bytes.Cut(goroutine, []byte("\n"))
		if bytes.Contains(header, []byte("[IO wait]")) &&
			bytes.Contains(frames, []byte(".readCancellationFixture(")) {
			return true
		}
	}
	return false
}
