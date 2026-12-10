//go:build linux && !android

package pty_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/bitshifthq/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func terminalForegroundGroup(fd int) (int, error) {
	// TIOCGPGRP writes a 32-bit pid_t even on 64-bit Linux.
	group, err := unix.IoctlGetUint32(fd, unix.TIOCGPGRP)
	return int(group), err
}

func waitForMarker(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		_, err := os.Stat(path)
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHeldSlaveProcess(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if sep < 0 || len(os.Args) != sep+3 {
		return
	}
	dir := os.Args[sep+2]
	switch os.Args[sep+1] {
	case "spawn":
		if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
			t.Fatal(err)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.Command(exe, "-test.run=^TestHeldSlaveProcess$", "--", "hold", dir)
		child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if err := waitForMarker(filepath.Join(dir, "exit-parent"), testTimeout); err != nil {
			t.Fatal(err)
		}
	case "hold":
		if _, err := io.WriteString(os.Stdout, "holding\r\n"); err != nil {
			t.Fatal(err)
		}
		if err := waitForMarker(filepath.Join(dir, "release"), testTimeout); err != nil {
			t.Fatal(err)
		}
		_ = os.Stdin.Close()
		_ = os.Stdout.Close()
		_ = os.Stderr.Close()
		if err := os.WriteFile(filepath.Join(dir, "released"), nil, 0o600); err != nil {
			os.Exit(2)
		}
	default:
		t.Fatal("unknown slave-holder mode")
	}
	os.Exit(0)
}

func TestCloseWithInheritedSlave(t *testing.T) {
	for _, mode := range []string{"close", "cancel"} {
		t.Run(mode, func(t *testing.T) { checkInheritedSlave(t, mode) })
	}
}

func checkInheritedSlave(t *testing.T, mode string) {
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	released := filepath.Join(dir, "released")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestHeldSlaveProcess$", "--", "spawn", dir}
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)
	session, err := pty.Start(ctx, exe, args, pty.Options{Env: childEnv()})
	if err != nil {
		t.Fatal(err)
	}
	var holding bool
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Error(err)
		}
		if holding {
			if err := waitForMarker(released, 2*time.Second); err != nil {
				t.Error(err)
			}
		}
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})
	readToken(t, bufio.NewReader(session), "holding\r\n")
	holding = true
	if err := os.WriteFile(filepath.Join(dir, "exit-parent"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := session.Wait()
	if err != nil || state == nil || !state.Success() || state.Pid() != session.PID() {
		t.Fatalf("Wait before shutdown = %v, %v", state, err)
	}

	type result struct {
		n   int
		err error
	}
	const callers = 4
	read, write := make(chan result, callers), make(chan result, callers)
	payload := make([]byte, 2*1024*1024)
	started := make(chan struct{}, 2*callers)
	for range callers {
		go func() {
			var buf [1]byte
			started <- struct{}{}
			n, err := session.Read(buf[:])
			read <- result{n, err}
		}()
		go func() {
			started <- struct{}{}
			n, err := session.Write(payload)
			write <- result{n, err}
		}()
	}
	for range 2 * callers {
		<-started
	}
	select {
	case got := <-read:
		t.Fatalf("Read returned while the descendant held the slave: %+v", got)
	case got := <-write:
		t.Fatalf("Write returned while the descendant held the slave: %+v", got)
	case <-time.After(20 * time.Millisecond):
	}

	timeout := time.After(2 * time.Second)
	if mode == "cancel" {
		cancel()
	} else {
		closed := make(chan error, 1)
		go func() { closed <- session.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatal(err)
			}
		case <-timeout:
			t.Fatal("Close waited for the descendant to release the slave")
		}
	}

	var partial int
	for range callers {
		select {
		case got := <-read:
			if got.n != 0 || !errors.Is(got.err, os.ErrClosed) {
				t.Errorf("Read after shutdown = %+v", got)
			}
		case <-timeout:
			t.Fatal("Read stayed blocked after shutdown")
		}
		select {
		case got := <-write:
			if got.n < 0 || got.n >= len(payload) || got.err == nil {
				t.Errorf("Write after shutdown = %+v", got)
			}
			if got.n > 0 {
				partial++
			}
		case <-timeout:
			t.Fatal("Write stayed blocked after shutdown")
		}
	}
	if partial == 0 {
		t.Error("no write reported the bytes accepted before backpressure")
	}
	if again, err := session.Wait(); err != nil || again != state {
		t.Errorf("Wait after shutdown = %v, %v; want original state %v", again, err, state)
	}
}
