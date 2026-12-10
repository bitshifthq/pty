package pty_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/bitshifthq/pty"
	"golang.org/x/sys/windows"
)

func TestRelativePATHUsesParentDirectory(t *testing.T) {
	exe, args := childCommand(t, "empty")
	t.Chdir(filepath.Dir(exe))
	t.Setenv("PATH", ".")
	t.Setenv("NoDefaultCurrentDirectoryInExePath", "1")
	t.Setenv("GODEBUG", "execerrdot=0")
	s, err := pty.Start(t.Context(), filepath.Base(exe), args, pty.Options{Dir: t.TempDir(), Env: childEnv()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if state, err := s.Wait(); err != nil || !state.Success() {
		t.Fatalf("Wait = %v, %v", state, err)
	}
}

func TestCloseAfterNaturalExitBeforeWait(t *testing.T) {
	s := testChild(t, pty.Options{}, "exit", "259", "exit-marker")
	readToken(t, bufio.NewReader(s), "exit-marker")
	child, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(s.PID()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(child) }()
	write(t, s, []byte{'q'})
	if status, err := windows.WaitForSingleObject(child, uint32(testTimeout/time.Millisecond)); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("waiting for the OS process to exit = %d, %v", status, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close after natural exit: %v", err)
	}
	state, err := s.Wait()
	if exit, ok := err.(*exec.ExitError); !ok || state.ExitCode() != 259 || exit.ProcessState != state {
		t.Fatalf("Wait = %v, %v, want exit code 259", state, err)
	}
}

func TestFinalReplyAfterResize(t *testing.T) {
	s := testChild(t, pty.Options{Size: pty.Size{Cols: 91, Rows: 37}}, "interactive-exit")
	in := bufio.NewReader(s)
	readToken(t, in, "size=91x37")
	if err := s.Resize(pty.Size{Cols: 103, Rows: 42}); err != nil {
		t.Fatal(err)
	}
	for range 1000 {
		write(t, s, []byte("s"))
		readToken(t, in, "size=")
		report, err := in.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(report, "103x42") {
			continue
		}

		write(t, s, []byte("xhello"))
		output, err := io.ReadAll(in)
		if err != nil {
			t.Fatal(err)
		}
		if state, err := s.Wait(); err != nil || !state.Success() {
			t.Fatalf("Wait = %v, %v", state, err)
		}
		if !bytes.Contains(output, []byte("reply=hello")) {
			t.Fatalf("missing final reply after resize and clean exit: %q", output[max(0, len(output)-256):])
		}
		return
	}
	t.Fatal("child did not observe resize")
}

func TestShutdownWithFullOutputPipe(t *testing.T) {
	for _, mode := range []string{"close", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := startChild(t, ctx, pty.Options{}, "flood-output")
			deadline := time.NewTimer(testTimeout)
			defer deadline.Stop()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				available, capacity, err := pty.OutputQueueForTest(s)
				if err != nil {
					t.Fatal(err)
				}
				if capacity != 0 && available >= capacity {
					break
				}
				select {
				case <-deadline.C:
					t.Fatalf("output pipe did not fill (%d of %d bytes)", available, capacity)
				case <-tick.C:
				}
			}

			writePending := make(chan struct{})
			writeDone := make(chan error, 1)
			go func() {
				input := bytes.Repeat([]byte("x"), 2*1024*1024)
				writeDone <- pty.WritePendingForTest(s, input, writePending, 2*testTimeout)
			}()
			deadline.Reset(testTimeout)
			select {
			case <-writePending:
			case err := <-writeDone:
				t.Fatalf("starting pending input write: %v", err)
			case <-deadline.C:
				t.Fatal("input write did not reach the operating system")
			}

			closeSession := func() {
				closed := make(chan error, 1)
				go func() { closed <- s.Close() }()
				if err := take(t, closed); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}
			if mode == "cancel" {
				cancel()
			} else {
				closeSession()
				if !pty.ChildReapedForTest(s) {
					t.Fatal("Close returned before reaping the child")
				}
			}
			if err := take(t, writeDone); !errors.Is(err, windows.ERROR_OPERATION_ABORTED) &&
				!errors.Is(err, windows.ERROR_BROKEN_PIPE) && !errors.Is(err, windows.ERROR_NO_DATA) {
				t.Fatalf("pending input write = %v, want interrupted I/O", err)
			}
			if mode == "cancel" {
				deadline.Reset(testTimeout)
				for !pty.ChildReapedForTest(s) {
					select {
					case <-deadline.C:
						t.Fatal("cancellation did not reap the child")
					case <-tick.C:
					}
				}
			}
			if n, err := s.Read(make([]byte, 1)); n != 0 || !errors.Is(err, os.ErrClosed) {
				t.Fatalf("Read after shutdown = %d, %v", n, err)
			}
			state, err := s.Wait()
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !ok || state == nil || state.Pid() != s.PID() || state != exit.ProcessState {
				t.Fatalf("Wait = %v, %v, want exit result for child %d", state, err, s.PID())
			}
			if mode == "cancel" {
				closeSession()
			}
		})
	}
}

func TestSuccessfulSessionsReleaseHandles(t *testing.T) {
	run := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()
		s := startChild(t, ctx, pty.Options{}, "empty")
		state, err := s.Wait()
		closeErr := s.Close()
		if err != nil || !state.Success() || closeErr != nil {
			t.Fatalf("Wait = %v, %v; Close = %v", state, err, closeErr)
		}
	}
	run()
	before := handleCount(t)
	for range 6 {
		run()
	}
	if after := handleCount(t); after > before {
		t.Fatalf("handles after successful sessions grew from %d to %d", before, after)
	}
}

var getProcessHandleCount = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")

func runInHandleTestProcess(t *testing.T) bool {
	t.Helper()
	const child = "PTY_HANDLE_TEST_CHILD"
	if os.Getenv(child) == "1" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Measure a process dedicated to this test. Go owns Windows handles for
	// scheduler threads, which can appear during an unrelated test or GC.
	// Use GOMAXPROCS=1 and disable automatic GC so the test also catches
	// handles that would otherwise be closed by a Go cleanup.
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+regexp.QuoteMeta(t.Name())+"$")
	// Keep .exe executable even when the caller has a custom PATHEXT.
	cmd.Env = append(childEnv(), child+"=1", "GOMAXPROCS=1", "GOGC=off", "GOMEMLIMIT=off", "PATHEXT=.EXE")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Windows handle test: %v\n%s", err, output)
	}
	return true
}

// Windows can allocate process-wide loader handles on the first failed
// CreateProcess. Initialize that state without creating a pseudoconsole so
// the handle baseline still precedes every failed PTY start.
func warmFailedStartHandleCount(t *testing.T, executable, missingDir, missingCommand string) {
	t.Helper()
	for _, test := range []struct{ command, dir string }{
		{executable, missingDir},
		{missingCommand, ""},
	} {
		app, err := windows.UTF16PtrFromString(test.command)
		if err != nil {
			t.Fatal(err)
		}
		var dir *uint16
		if test.dir != "" {
			dir, err = windows.UTF16PtrFromString(test.dir)
			if err != nil {
				t.Fatal(err)
			}
		}
		var info windows.ProcessInformation
		startup := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{}))}
		err = windows.CreateProcess(app, nil, nil, nil, false, 0, nil, dir, &startup, &info)
		if err == nil {
			_ = windows.TerminateProcess(info.Process, 1)
			_ = windows.CloseHandle(info.Thread)
			_ = windows.CloseHandle(info.Process)
			t.Fatal("native warm-up unexpectedly started a process")
		}
		if err != windows.ERROR_DIRECTORY && err != windows.ERROR_PATH_NOT_FOUND && err != windows.ERROR_FILE_NOT_FOUND {
			t.Fatalf("native warm-up launch of %q in %q: %v", test.command, test.dir, err)
		}
	}
}

func handleCount(t testing.TB) int {
	t.Helper()
	var count uint32
	ok, _, err := getProcessHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&count)))
	if ok == 0 {
		t.Fatal(err)
	}
	return int(count)
}
