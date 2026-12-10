//go:build linux || (darwin && !ios) || dragonfly || freebsd || netbsd || openbsd || solaris

package pty_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bitshifthq/pty"
	"golang.org/x/sys/unix"
)

func TestStartCommandResolution(t *testing.T) {
	exe, short := childCommand(t, "argv", "short argument")
	long := append(slices.Clone(short), "", `quotes "`, "6", "7", "8", "9")
	bin := t.TempDir()
	const name = "pty-test-command"
	if err := os.Symlink(exe, filepath.Join(bin, name)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("GORACE", "atexit_sleep_ms=0")

	for _, test := range []struct {
		name         string
		path         string
		dir          string
		args         []string
		relativePATH bool
	}{
		{"PATH", name, "", short, false},
		{"relative to child directory", "./" + name, bin, long, false},
		{"relative PATH uses parent directory", name, t.TempDir(), short, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.relativePATH {
				t.Chdir(filepath.Dir(bin))
				t.Setenv("PATH", filepath.Base(bin))
				t.Setenv("GODEBUG", "execerrdot=0")
			}
			ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
			defer cancel()
			s, err := pty.Start(ctx, test.path, test.args, pty.Options{Dir: test.dir})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			want := fmt.Sprintf("%q\n", append([]string{test.path}, test.args...))
			if got, err := bufio.NewReader(s).ReadString('\n'); err != nil || got != want {
				t.Fatalf("child argv = %q, %v, want %q", got, err, want)
			}
			write(t, s, []byte{'q'})
			if _, err := s.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("implicit current directory refused", func(t *testing.T) {
		t.Chdir(bin)
		t.Setenv("PATH", ".")
		t.Setenv("GODEBUG", "execerrdot=1")
		s, err := pty.Start(t.Context(), name, short, pty.Options{})
		if s != nil {
			_ = s.Close()
		}
		if s != nil || !errors.Is(err, exec.ErrDot) {
			t.Fatalf("Start = %v, %v, want ErrDot", s, err)
		}
	})
}

func TestConcurrentStart(t *testing.T) {
	// Keep four masters open together to initialize the pollable fallback
	// before taking the descriptor count.
	var warm [4]*pty.Session
	for i := range warm {
		warm[i] = testChild(t, pty.Options{}, "empty")
	}
	for _, s := range warm {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	handles := handleCount(t)

	const children = 32
	exe, args := childCommand(t, "pid")
	options := pty.Options{Env: childEnv()}
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	type result struct {
		session *pty.Session
		err     error
	}
	ready := make(chan struct{}, children)
	start := make(chan struct{})
	results := make(chan result, children)
	for range children {
		go func() {
			ready <- struct{}{}
			<-start
			s, err := pty.Start(ctx, exe, args, options)
			results <- result{s, err}
		}()
	}
	for range children {
		<-ready
	}
	close(start)

	sessions := make([]*pty.Session, 0, children)
	pids := make(map[int]struct{}, children)
	for range children {
		result := take(t, results)
		if result.err != nil {
			t.Error(result.err)
			continue
		}
		s := result.session
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
		sessions = append(sessions, s)
		if _, exists := pids[s.PID()]; exists {
			t.Errorf("multiple live sessions report PID %d", s.PID())
		}
		pids[s.PID()] = struct{}{}
		readToken(t, bufio.NewReader(s), fmt.Sprintf("pid=%d;", s.PID()))
	}

	for _, s := range sessions {
		write(t, s, []byte{'q'})
		state, err := s.Wait()
		if err != nil || !state.Success() || state.Pid() != s.PID() {
			t.Errorf("Wait for PID %d = %v, %v", s.PID(), state, err)
		}
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}
	if got := handleCount(t); got != handles {
		t.Errorf("descriptor count after closing the wave = %d, want %d", got, handles)
	}
}

func runInHandleTestProcess(*testing.T) bool { return false }

func warmFailedStartHandleCount(*testing.T, string, string, string) {}

func handleCount(t testing.TB) int {
	t.Helper()
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		return len(entries)
	}
	// macOS /dev/fd exposes the standard streams only. Sample the first
	// 2048 slots, which cover the descriptors used in these tests.
	count := 0
	for fd := range 2048 {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil {
			count++
		}
	}
	return count
}
