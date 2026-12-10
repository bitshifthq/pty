// Package pty runs commands in native pseudoterminals. A session connects the
// child's standard streams to the terminal. The operating system controls
// line editing, echo, and terminal signals. On Windows, ConPTY carries UTF-8
// input and rendered VT output. To run a Windows command script, start its
// interpreter explicitly.
package pty

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
)

// ErrUnsupported indicates that the operating system lacks a compatible PTY
// backend.
var ErrUnsupported = errors.New("pty: unsupported platform")

// Size contains the terminal dimensions. Cols and Rows are in character cells
// and range from 1 to 32767 when specified. PixelWidth and PixelHeight are
// optional. Zero leaves that dimension unspecified. Windows ignores pixels.
type Size struct {
	Cols, Rows              uint16
	PixelWidth, PixelHeight uint16
}

func (s Size) valid() bool {
	return s.Cols > 0 && s.Cols <= 32767 && s.Rows > 0 && s.Rows <= 32767
}

// Options configures the child and its terminal.
type Options struct {
	Size Size     // Initial size. Zero Cols and Rows select 80 columns and 24 rows.
	Dir  string   // Working directory. Empty inherits the parent's directory.
	Env  []string // Environment entries. Nil inherits the parent's environment.
}

// Session owns one terminal and its immediate child. Use Start to create a
// session. The zero value is unusable. A Session must not be copied.
//
// Its methods are safe for concurrent use. Use one reader for ordered output,
// and serialize writes or resize requests whose order matters.
type Session struct {
	term       terminal
	child      *os.Process
	stopCancel atomic.Pointer[func() bool]

	waitMu    sync.Mutex  // guards state and waitErr
	waitReady atomic.Bool // publishes the immutable Wait result
	closeOnce sync.Once
	state     *os.ProcessState
	waitErr   error
	closeErr  error
}

// pendingCancel occupies stopCancel until AfterFunc returns its stop function.
var pendingCancel func() bool

var _ io.ReadWriteCloser = (*Session)(nil)

// Start allocates a terminal and launches name with args. It resolves a bare
// command name on the parent's PATH, before applying options.Dir. It returns
// ErrUnsupported if the host lacks a compatible backend.
//
// If Start observes cancellation before creating the child, it returns the
// context error. Cancellation racing process creation can return a session
// that is already closing. After process creation, cancellation shuts down the
// session as Close does. Call Close after every successful Start.
func Start(ctx context.Context, name string, args []string, options Options) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Size.Cols == 0 && options.Size.Rows == 0 {
		options.Size.Cols = 80
		options.Size.Rows = 24
	}
	if !options.Size.valid() {
		return nil, fmt.Errorf("pty: invalid initial size %dx%d", options.Size.Cols, options.Size.Rows)
	}
	for _, entry := range options.Env {
		if strings.IndexByte(entry, 0) >= 0 {
			return nil, errors.New("pty: environment contains NUL")
		}
	}
	s := new(Session)
	child, err := s.term.start(ctx, name, args, options)
	if err != nil {
		return nil, err
	}
	s.child = child
	if ctx.Done() != nil {
		s.stopCancel.Store(&pendingCancel)
		stop := context.AfterFunc(ctx, s.shutdown)
		if !s.stopCancel.CompareAndSwap(&pendingCancel, &stop) {
			stop()
		}
	}
	return s, nil
}

// PID returns the immediate child's process ID. It remains available after
// Wait or Close. The OS can reuse the ID after the child exits.
func (s *Session) PID() int { return s.child.Pid }

// Read reads terminal output into p. It can return fewer bytes than requested.
// Consume the returned bytes before handling the error. io.EOF marks the end
// of terminal output. Keep p exclusively owned until Read returns.
func (s *Session) Read(p []byte) (int, error) {
	n, err := s.term.read(p)
	if terminalEOF(err) {
		err = io.EOF
	}
	return n, err
}

// Write sends terminal input from p. A slow child can block Write until the
// terminal accepts more input. A short write returns an error. Keep p unchanged
// until Write returns.
func (s *Session) Write(p []byte) (int, error) {
	return s.term.write(p)
}

// Resize requests a new terminal size with explicit Cols and Rows.
// On Unix, a zero pixel dimension clears that dimension. A size change can
// send SIGWINCH to the foreground process group. On Windows, the child can
// observe the new size after Resize returns.
func (s *Session) Resize(size Size) error {
	if !size.valid() {
		return fmt.Errorf("pty: invalid size %dx%d", size.Cols, size.Rows)
	}
	return s.term.resize(size)
}

// Wait reaps the immediate child and returns its process state and exit
// result. An unsuccessful exit returns an *exec.ExitError. Every call returns
// the same result, including after cancellation.
//
// Wait leaves the terminal open. On Linux, a descendant that holds the
// terminal open can keep output active after Wait returns. Read while the
// child runs. A child can block on output, and macOS can discard unread output
// at exit.
func (s *Session) Wait() (*os.ProcessState, error) {
	if s.waitReady.Load() {
		return s.state, s.waitErr
	}
	return s.await(true)
}

func (s *Session) await(reportExit bool) (*os.ProcessState, error) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	if s.state == nil && s.waitErr == nil {
		s.state, s.waitErr = s.child.Wait()
	}
	if reportExit && !s.waitReady.Load() {
		if s.waitErr == nil && !s.state.Success() {
			s.waitErr = &exec.ExitError{ProcessState: s.state}
		}
		s.waitReady.Store(true)
	}
	return s.state, s.waitErr
}

// Close terminates a live immediate child, closes the terminal, and reaps the
// child. Descendants are subject to the operating system's terminal hangup
// behavior. If termination fails, Close still closes the terminal and reports
// the error. Wait remains available. Repeated calls return the same result.
//
// Close can discard unread output. It wakes blocked reads and writes with an
// error matching os.ErrClosed if closure wins the race with I/O. A Linux
// kernel wake failure is reported by Close and can leave I/O blocked until
// the kernel releases it.
func (s *Session) Close() error {
	s.shutdown()
	return s.closeErr
}

func (s *Session) shutdown() {
	s.closeOnce.Do(func() {
		killErr := s.term.kill(s.child)
		closeErr := s.term.close()
		var waitErr error
		if killErr == nil {
			state, err := s.await(false)
			if state == nil {
				waitErr = err
			}
		}
		s.closeErr = errors.Join(killErr, closeErr, waitErr)
	})
	// A custom context's stop hook can call Wait or Close.
	if s.stopCancel.Load() != nil {
		if stop := s.stopCancel.Swap(nil); stop != nil && stop != &pendingCancel {
			(*stop)()
		}
	}
}
