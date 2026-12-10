//go:build !ios

package pty

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func newPollablePair(t *testing.T) (*terminal, func() error) {
	t.Helper()
	master, slave, err := openPair()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(slave) })
	file, err := openPollableMaster(master)
	if err != nil {
		t.Fatal(err)
	}
	pt := &terminal{master: file}
	pt.masterStarted()
	closeMaster := sync.OnceValue(pt.close)
	t.Cleanup(func() { _ = closeMaster() })
	return pt, closeMaster
}

func TestDarwinSelectSlotAfterFailedStart(t *testing.T) {
	before := selectMasterOpen.Load()
	session, err := Start(context.Background(), filepath.Join(t.TempDir(), "missing"), nil, Options{})
	if err == nil {
		_ = session.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Start with a missing executable = %v, want os.ErrNotExist", err)
	}
	if after := selectMasterOpen.Load(); after != before {
		t.Errorf("select slot occupied after failed Start = %t, want %t", after, before)
	}
}

func TestSelectCloseWithOpenSlave(t *testing.T) {
	if runtime.NumCPU() < 2 || runtime.GOMAXPROCS(0) < 2 {
		t.Skip("direct waits require multiple CPUs and Go processors")
	}
	before := selectMasterOpen.Load()
	master, slave, err := openPair()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(slave) }()
	if _, err = term.MakeRaw(slave); err != nil {
		_ = unix.Close(master)
		t.Fatal(err)
	}
	var pt terminal
	if err = pt.openMaster(master); err != nil {
		t.Fatal(err)
	}
	if pt.selected == nil {
		pt.discardMaster()
		t.Fatal("test needs an available select slot")
	}
	if n, err := pt.read(nil); n != 0 || err != nil {
		t.Errorf("empty Read on open master = %d, %v", n, err)
	}
	if n, err := pt.write(nil); n != 0 || err != nil {
		t.Errorf("empty Write on open master = %d, %v", n, err)
	}

	type result struct {
		write bool
		n     int
		err   error
	}
	const callers = 4
	payload := make([]byte, 1<<20)
	started := make(chan struct{}, 2*callers)
	done := make(chan result, 2*callers)
	for range callers {
		go func() {
			var p [1]byte
			started <- struct{}{}
			n, err := pt.read(p[:])
			done <- result{n: n, err: err}
		}()
		go func() {
			started <- struct{}{}
			n, err := pt.write(payload)
			done <- result{write: true, n: n, err: err}
		}()
	}
	for range 2 * callers {
		<-started
	}
	// Readiness at the slave proves that a blocked writer has made progress.
	slaveInput := []unix.PollFd{{Fd: int32(slave), Events: unix.POLLIN}}
	n, err := unix.Poll(slaveInput, 2000)
	for err == unix.EINTR {
		n, err = unix.Poll(slaveInput, 2000)
	}
	if n != 1 || err != nil || slaveInput[0].Revents&unix.POLLIN == 0 {
		_ = pt.close()
		t.Fatalf("waiting for slave input: ready=%d events=%#x err=%v", n, slaveInput[0].Revents, err)
	}
	select {
	case r := <-done:
		_ = pt.close()
		t.Fatalf("I/O returned before Close with an open slave: %+v", r)
	default:
	}

	closed := make(chan error, 1)
	go func() { closed <- pt.close() }()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-timer.C:
		t.Fatal("Close did not wake the blocked I/O")
	}
	if after := selectMasterOpen.Load(); after != before {
		t.Errorf("select slot occupied after Close = %t, want %t", after, before)
	}
	accepted := 0
	for range 2 * callers {
		select {
		case r := <-done:
			if !errors.Is(r.err, os.ErrClosed) {
				t.Errorf("I/O after Close = %+v, want os.ErrClosed", r)
			}
			if r.write {
				if r.n < 0 || r.n >= len(payload) {
					t.Errorf("blocked Write returned %d bytes of %d", r.n, len(payload))
				}
				accepted += r.n
			} else if r.n != 0 {
				t.Errorf("blocked Read returned %d bytes", r.n)
			}
		case <-timer.C:
			t.Fatal("I/O stayed blocked after Close")
		}
	}
	if accepted == 0 {
		t.Error("no writer reported the bytes accepted before Close")
	}
	if n, err := pt.read(nil); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Errorf("empty Read on closed master = %d, %v", n, err)
	}
	if n, err := pt.write(nil); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Errorf("empty Write on closed master = %d, %v", n, err)
	}
}

func TestSelectDescriptorFallback(t *testing.T) {
	master, slave, err := openPair()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(slave) }()
	defer func() { _ = unix.Close(master) }()
	high, err := unix.FcntlInt(uintptr(master), unix.F_DUPFD_CLOEXEC, selectFDLimit)
	if err != nil {
		t.Skipf("cannot allocate descriptor %d or higher: %v", selectFDLimit, err)
	}
	var pt terminal
	if err := pt.openMaster(high); err != nil {
		t.Fatal(err)
	}
	pt.masterStarted()
	defer func() { _ = pt.close() }()
	if pt.selected != nil {
		t.Fatal("high descriptor was admitted to the select path")
	}
	if err := pt.resize(Size{Cols: 100, Rows: 40}); err != nil {
		t.Fatal(err)
	}
	var got [1]byte
	if n, err := unix.Write(slave, []byte{'k'}); n != 1 || err != nil {
		t.Fatalf("slave write returned %d, %v", n, err)
	}
	if n, err := pt.read(got[:]); n != 1 || err != nil || got[0] != 'k' {
		t.Fatalf("Read returned %d, %v, %q", n, err, got)
	}
}
