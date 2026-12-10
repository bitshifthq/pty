//go:build !ios

package pty_test

import (
	"context"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/bitshifthq/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func terminalForegroundGroup(fd int) (int, error) {
	return unix.IoctlGetInt(fd, unix.TIOCGPGRP)
}

func TestDarwinDrainChild(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if sep < 0 || len(os.Args) != sep+2 || os.Args[sep+1] != "drain-child" {
		return
	}
	fd := int(os.Stdout.Fd())
	if _, err := term.MakeRaw(fd); err != nil {
		t.Fatal(err)
	}
	write(t, os.Stdout, testPayload)
	if err := unix.IoctlSetInt(fd, unix.TIOCDRAIN, 0); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func TestDarwinReadWhileWaitingForDrainingChild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)
	s, err := pty.Start(ctx, exe, []string{"-test.run=^TestDarwinDrainChild$", "--", "drain-child"}, pty.Options{Env: childEnv()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	type result struct {
		state *os.ProcessState
		err   error
	}
	waited := make(chan result, 1)
	go func() {
		state, err := s.Wait()
		waited <- result{state, err}
	}()

	readExact(t, s, make([]byte, len(testPayload)), testPayload)
	var extra [1]byte
	if n, err := s.Read(extra[:]); n != 0 || err != io.EOF {
		t.Fatalf("Read after draining = %d, %v, want 0, EOF", n, err)
	}
	got := take(t, waited)
	if got.err != nil || got.state == nil || !got.state.Success() || got.state.Pid() != s.PID() {
		t.Fatalf("Wait = %v, %v, want successful exit for PID %d", got.state, got.err, s.PID())
	}
}
