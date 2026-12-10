//go:build linux || (darwin && !ios) || dragonfly || freebsd || netbsd || openbsd || solaris || windows

package pty_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"
	"weak"

	"github.com/bitshifthq/pty"
	"golang.org/x/term"
)

const testTimeout = 15 * time.Second

func childCommand(t testing.TB, mode string, args ...string) (string, []string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe, append([]string{"-test.run=^TestChildProcess$", "--", mode}, args...)
}

func childEnv() []string {
	return append(os.Environ(), "GORACE=atexit_sleep_ms=0")
}

func startChild(t testing.TB, ctx context.Context, options pty.Options, mode string, args ...string) *pty.Session {
	t.Helper()
	exe, argv := childCommand(t, mode, args...)
	if options.Env == nil {
		options.Env = childEnv()
	}
	s, err := pty.Start(ctx, exe, argv, options)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func testChild(t *testing.T, options pty.Options, mode string, args ...string) *pty.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)
	s := startChild(t, ctx, options, mode, args...)
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestChildProcess(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if sep < 0 {
		return
	}
	if err := runChild(os.Args[sep+1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func runChild(args []string) error {
	if args[0] == "empty" {
		return nil
	}
	if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
		return err
	}

	switch args[0] {
	case "flood-output":
		line := bytes.Repeat([]byte("0123456789 scrolling output\r\n"), 1024)
		for range 2048 {
			if _, err := os.Stdout.Write(line); err != nil {
				return err
			}
		}
		return errors.New("terminal accepted the entire output flood")
	case "final-output":
		_, err := os.Stdout.Write(testPayload)
		return err
	case "argv":
		if _, err := fmt.Fprintf(os.Stdout, "%q\n", os.Args); err != nil {
			return err
		}
		var ack [1]byte
		_, err := io.ReadFull(os.Stdin, ack[:])
		return err
	case "pid":
		if _, err := fmt.Fprintf(os.Stdout, "pid=%d;\r\n", os.Getpid()); err != nil {
			return err
		}
		var ack [1]byte
		_, err := io.ReadFull(os.Stdin, ack[:])
		return err
	case "interactive", "interactive-exit":
		if !term.IsTerminal(int(os.Stderr.Fd())) {
			return errors.New("stderr is not a terminal")
		}
		in := bufio.NewReader(os.Stdin)
		for {
			width, height, err := term.GetSize(int(os.Stdout.Fd()))
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(os.Stdout, "size=%dx%d\r\n", width, height); err != nil {
				return err
			}
			action, err := in.ReadByte()
			if err != nil {
				return err
			}
			switch action {
			case 's':
				continue
			case 'x':
				var body [5]byte
				if _, err := io.ReadFull(in, body[:]); err != nil {
					return err
				}
				if _, err := fmt.Fprintf(os.Stderr, "reply=%s\r\n", body); err != nil {
					return err
				}
				if args[0] == "interactive-exit" {
					return nil
				}
				_, err := in.ReadByte()
				return err
			default:
				return fmt.Errorf("unexpected action %q", action)
			}
		}
	case "exit", "tail":
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(os.Stdout, "dir=%s env=%s arg=%s\r\n", filepath.Base(wd), os.Getenv("PTY_TEST_VALUE"), args[2])
		if err != nil {
			return err
		}
		if args[0] == "exit" {
			var ack [1]byte
			if _, err := io.ReadFull(os.Stdin, ack[:]); err != nil {
				return err
			}
		}
		code, err := strconv.Atoi(args[1])
		if err != nil {
			return err
		}
		os.Exit(code)
	case "idle", "hold-input":
		if _, err := io.WriteString(os.Stdout, "ready\r\n"); err != nil {
			return err
		}
		if args[0] == "hold-input" {
			var first [1]byte
			if _, err := io.ReadFull(os.Stdin, first[:]); err != nil {
				return err
			}
			if _, err := io.WriteString(os.Stdout, "input received\r\n"); err != nil {
				return err
			}
		}
		for {
			time.Sleep(time.Hour)
		}
	case "input", "output", "echo":
		return childTransfer(args)
	case "echo-during-output":
		return childEchoDuringOutput(args[1:])
	}
	return fmt.Errorf("unknown child mode %q", args[0])
}

func readToken(t testing.TB, in *bufio.Reader, token string) {
	t.Helper()
	recent := make([]byte, 0, 256)
	for range 256 * 1024 {
		b, err := in.ReadByte()
		if err != nil {
			t.Fatalf("reading %q after %q: %v", token, recent, err)
		}
		if len(recent) == cap(recent) {
			recent = append(recent[:0], recent[len(recent)-len(token):]...)
		}
		recent = append(recent, b)
		if bytes.HasSuffix(recent, []byte(token)) {
			return
		}
	}
	t.Fatalf("missing %q, tail %q", token, recent)
}

func write(t testing.TB, w io.Writer, b []byte) {
	t.Helper()
	if n, err := w.Write(b); n != len(b) || err != nil {
		t.Fatalf("Write = %d/%d, %v", n, len(b), err)
	}
}

func take[T any](t *testing.T, ready <-chan T) T {
	t.Helper()
	select {
	case value := <-ready:
		return value
	case <-time.After(testTimeout):
		t.Fatal("operation did not finish")
		var zero T
		return zero
	}
}

func TestInheritEnvironment(t *testing.T) {
	t.Setenv("PTY_TEST_VALUE", "inherited")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	exe, args := childCommand(t, "exit", "0", "inherited")
	s, err := pty.Start(ctx, exe, args, pty.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	readToken(t, bufio.NewReader(s), "env=inherited")
	write(t, s, []byte("q"))
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestSessionPID(t *testing.T) {
	s := testChild(t, pty.Options{}, "pid")
	pid := s.PID()
	if pid <= 0 || pid == os.Getpid() {
		t.Fatalf("invalid child PID %d", pid)
	}
	in := bufio.NewReader(s)
	readToken(t, in, fmt.Sprintf("pid=%d;", pid))
	write(t, s, []byte("q"))
	state, err := s.Wait()
	if err != nil || state.Pid() != pid {
		t.Fatalf("Wait = %v, %v, PID = %d", state, err, pid)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := s.PID(); got != pid {
		t.Fatalf("PID after close = %d, want %d", got, pid)
	}
}

func TestSessionInteractive(t *testing.T) {
	s := testChild(t, pty.Options{Size: pty.Size{Cols: 91, Rows: 37}}, "interactive")
	in := bufio.NewReader(s)
	readToken(t, in, "size=91x37")
	if err := s.Resize(pty.Size{Cols: 103, Rows: 42}); err != nil {
		t.Fatal(err)
	}
	// ConPTY sends the size on a separate channel. Request it until the
	// child observes the resize.
	for i := 0; ; i++ {
		write(t, s, []byte("s"))
		readToken(t, in, "size=")
		size, err := in.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains([]byte(size), []byte("103x42")) {
			break
		}
		if i == 99 {
			t.Fatalf("child did not observe resize: %q", size)
		}
		time.Sleep(10 * time.Millisecond)
	}
	write(t, s, []byte("xhello"))
	readToken(t, in, "reply=hello")
	write(t, s, []byte("q"))
	if _, err := io.Copy(io.Discard, in); err != nil {
		t.Fatal(err)
	}
	if state, err := s.Wait(); err != nil || !state.Success() {
		t.Fatalf("Wait = %v, %v", state, err)
	}
}

func TestExitStatus(t *testing.T) {
	options := pty.Options{Dir: t.TempDir(), Env: append(childEnv(), "PTY_TEST_VALUE=one", "PTY_TEST_VALUE=two")}
	s := testChild(t, options, "exit", "23", `hello "wide" world`)
	in := bufio.NewReader(s)
	readToken(t, in, "dir="+filepath.Base(options.Dir)+" env=two")
	readToken(t, in, `arg=hello "wide" world`)
	write(t, s, []byte("q"))
	state, err := s.Wait()
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || state.ExitCode() != 23 || exit.ProcessState != state {
		t.Fatalf("Wait = %v, %v", state, err)
	}
	if _, err := io.Copy(io.Discard, in); err != nil {
		t.Fatal(err)
	}
	if again, againErr := s.Wait(); again != state || againErr != err {
		t.Fatalf("second Wait = %v, %v", again, againErr)
	}
}

func TestConcurrentWaitAfterClose(t *testing.T) {
	s := testChild(t, pty.Options{}, "idle")
	readToken(t, bufio.NewReader(s), "ready")
	pid := s.PID()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	type result struct {
		state *os.ProcessState
		err   error
	}
	const waiters = 8
	start := make(chan struct{})
	done := make(chan result, waiters)
	for range waiters {
		go func() {
			<-start
			state, err := s.Wait()
			done <- result{state, err}
		}()
	}
	close(start)

	first := take(t, done)
	exit, ok := errors.AsType[*exec.ExitError](first.err)
	if first.state == nil || first.state.Success() || first.state.Pid() != pid ||
		!ok || exit.ProcessState != first.state {
		t.Fatalf("Wait after Close = %v, %v", first.state, first.err)
	}
	for range waiters - 1 {
		if other := take(t, done); other != first {
			t.Fatalf("Wait after Close returned (%v, %v), first Wait returned (%v, %v)",
				other.state, other.err, first.state, first.err)
		}
	}
}

func TestWaitLeavesTerminalOpen(t *testing.T) {
	mode, args := "tail", []string{"0", "tail-marker"}
	if runtime.GOOS == "dragonfly" {
		// DragonFly drains queued terminal output before the child exits.
		// TestReadFinalOutputDuringWait covers draining concurrently.
		mode, args = "empty", nil
	}
	s := testChild(t, pty.Options{}, mode, args...)
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(s)
	if err != nil {
		t.Fatal(err)
	}
	if (runtime.GOOS == "linux" || runtime.GOOS == "windows") && !bytes.Contains(output, []byte("tail-marker")) {
		t.Fatalf("missing final output: %q", output)
	}
}

func TestCancellationUnblocksReadAndWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	s := startChild(t, ctx, pty.Options{}, "idle")
	t.Cleanup(func() { _ = s.Close() })
	in := bufio.NewReader(s)
	readToken(t, in, "ready")

	type result struct {
		state *os.ProcessState
		err   error
	}
	readDone := make(chan error, 1)
	waitDone := make(chan result, 2)
	go func() {
		_, err := io.Copy(io.Discard, in)
		readDone <- err
	}()
	for range 2 {
		go func() {
			state, err := s.Wait()
			waitDone <- result{state, err}
		}()
	}
	select {
	case err := <-readDone:
		t.Fatalf("idle read ended before cancellation: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	if err := take(t, readDone); err != nil && !errors.Is(err, os.ErrClosed) {
		t.Fatalf("blocked read: %v", err)
	}
	first, second := take(t, waitDone), take(t, waitDone)
	if _, ok := errors.AsType[*exec.ExitError](first.err); first != second || !ok || first.state.Success() {
		t.Fatalf("Wait results = %v, %v", first, second)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Resize(pty.Size{Cols: 80, Rows: 24}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Resize after Close = %v", err)
	}
}

func TestConcurrentResizeAndClose(t *testing.T) {
	s := testChild(t, pty.Options{}, "idle")
	readToken(t, bufio.NewReader(s), "ready")
	resized := make(chan error, 3)
	closed := make(chan error, 3)
	for range 3 {
		go func() {
			for i := range 20 {
				err := s.Resize(pty.Size{Cols: uint16(80 + i), Rows: 24})
				if err != nil {
					resized <- err
					return
				}
			}
			resized <- nil
		}()
		go func() { closed <- s.Close() }()
	}
	for range 3 {
		if err := take(t, resized); err != nil && !errors.Is(err, os.ErrClosed) {
			// When the OS detaches the terminal before Close acquires it, a
			// resize racing with shutdown may return that native error.
			if _, ok := errors.AsType[*os.SyscallError](err); !ok {
				t.Errorf("Resize: %v", err)
			}
		}
		if err := take(t, closed); err != nil {
			t.Errorf("Close: %v", err)
		}
	}
}

type cancelAfterInitialErr struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelAfterInitialErr) Err() error {
	err := c.Context.Err()
	if err == nil {
		c.cancel()
	}
	return err
}

func TestStartCanceledBeforeLaunch(t *testing.T) {
	warm := testChild(t, pty.Options{}, "empty")
	if err := warm.Close(); err != nil {
		t.Fatal(err)
	}
	before := handleCount(t)
	exe, args := childCommand(t, "empty")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s, err := pty.Start(ctx, exe, args, pty.Options{}); s != nil || !errors.Is(err, context.Canceled) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("pre-canceled Start = %v, %v", s, err)
	}
	for range 8 {
		ctx, cancel := context.WithCancel(t.Context())
		session, err := pty.Start(cancelAfterInitialErr{Context: ctx, cancel: cancel}, exe, args, pty.Options{})
		if session != nil {
			pid := session.PID()
			if closeErr := session.Close(); closeErr != nil {
				t.Error(closeErr)
			}
			t.Fatalf("Start launched child %d after cancellation, error = %v", pid, err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error = %v, want context.Canceled", err)
		}
	}
	if after := handleCount(t); after > before {
		t.Errorf("handles after canceled starts grew from %d to %d", before, after)
	}
}

func TestFailedStartReleasesHandles(t *testing.T) {
	if runInHandleTestProcess(t) {
		return
	}
	if runtime.GOOS == "windows" {
		// Keep Windows loader initialization and the measured calls on the
		// same thread. Scheduling on another Go thread can add runtime events.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	exe, args := childCommand(t, "empty")
	missingDir := filepath.Join(t.TempDir(), "missing")
	missingCommand := filepath.Join(missingDir, "missing.exe")
	failures := []struct {
		name    string
		command string
		options pty.Options
	}{
		{"empty command", "", pty.Options{Dir: filepath.Dir(missingDir)}},
		{"missing directory", exe, pty.Options{Dir: missingDir}},
		{"missing command", missingCommand, pty.Options{}},
		{"invalid size", exe, pty.Options{Size: pty.Size{Cols: 1}}},
		{"invalid environment", exe, pty.Options{Env: []string{"X=\x00"}}},
	}

	handles := handleCount(t)
	s := testChild(t, pty.Options{}, "idle")
	if got := handleCount(t); got <= handles {
		t.Fatalf("handle counter did not observe a live session: %d -> %d", handles, got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	warmFailedStartHandleCount(t, exe, missingDir, missingCommand)
	handles = handleCount(t)
	for _, entry := range failures {
		for range 5 {
			s, err := pty.Start(t.Context(), entry.command, args, entry.options)
			if s != nil {
				_ = s.Close()
			}
			if s != nil || err == nil {
				t.Errorf("%s: Start = %v, %v, want a nil session and an error", entry.name, s, err)
				break
			}
			if runtime.GOOS == "windows" && entry.command == missingCommand {
				if launch, ok := errors.AsType[*os.PathError](err); !ok || launch.Op != "CreateProcess" {
					t.Errorf("%s: Start error = %v, want a CreateProcess failure", entry.name, err)
					break
				}
			}
		}
		if runtime.GOOS == "windows" {
			t.Logf("handles after %s: %d (baseline %d)", entry.name, handleCount(t), handles)
		}
	}
	got := handleCount(t)
	if runtime.GOOS == "windows" {
		// Starting with Windows 11 24H2, ClosePseudoConsole can return
		// before Windows releases the pseudoconsole's handles.
		deadline := time.Now().Add(testTimeout)
		for got > handles && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			got = handleCount(t)
		}
	}
	if got > handles {
		t.Errorf("handles grew from %d to %d", handles, got)
	}
}

type reentrantStopContext struct {
	context.Context
	done <-chan struct{}
	stop func()
}

func (c *reentrantStopContext) Done() <-chan struct{} { return c.done }

func (c *reentrantStopContext) AfterFunc(func()) func() bool {
	return func() bool {
		c.stop()
		return true
	}
}

func TestCloseAllowsReentrantContextStop(t *testing.T) {
	parent := &reentrantStopContext{Context: context.Background(), done: make(chan struct{})}
	session := startChild(t, parent, pty.Options{}, "idle")
	t.Cleanup(func() { _ = session.Close() })

	reentered := make(chan error, 1)
	parent.stop = func() {
		_, _ = session.Wait()
		reentered <- session.Close()
	}
	closed := make(chan error, 1)
	go func() { closed <- session.Close() }()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return when the context stop hook called Wait and Close")
	}
	select {
	case err := <-reentered:
		if err != nil {
			t.Errorf("Close from context stop hook: %v", err)
		}
	default:
		t.Fatal("context stop hook did not run")
	}
}

type contextPayload [1 << 20]byte

type contextValueKey struct{}

type cancelOnDone struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelOnDone) Done() <-chan struct{} {
	c.cancel()
	return c.Context.Done()
}

func TestClosedSessionReleasesContextValue(t *testing.T) {
	for _, shutdown := range []string{"close", "cancel", "cancel-during-start"} {
		t.Run(shutdown, func(t *testing.T) {
			session, value := closeSessionWithContextValue(t, shutdown)
			for range 10 {
				runtime.GC()
				if value.Value() == nil {
					runtime.KeepAlive(session)
					return
				}
				runtime.Gosched()
			}
			runtime.KeepAlive(session)
			t.Fatal("closed session still retains its parent context value")
		})
	}
}

func closeSessionWithContextValue(t *testing.T, shutdown string) (*pty.Session, weak.Pointer[contextPayload]) {
	t.Helper()

	payload := new(contextPayload)
	ref := weak.Make(payload)
	parent := context.WithValue(context.Background(), contextValueKey{}, payload)
	ctx, cancel := context.WithTimeout(parent, testTimeout)
	defer cancel()

	if shutdown == "cancel-during-start" {
		ctx = cancelOnDone{Context: ctx, cancel: cancel}
	}
	session := startChild(t, ctx, pty.Options{}, "idle")
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})

	if shutdown != "close" {
		if shutdown == "cancel" {
			cancel()
		}
		exited := make(chan error, 1)
		go func() {
			_, err := session.Wait()
			exited <- err
		}()
		err := take(t, exited)
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			t.Fatalf("Wait after cancellation = %v, want *exec.ExitError", err)
		}
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	return session, ref
}
