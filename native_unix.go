//go:build linux || (darwin && !ios) || dragonfly || freebsd || netbsd || openbsd || solaris

package pty

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	masterFlags = unix.O_RDWR | unix.O_NOCTTY | unix.O_CLOEXEC | unix.O_NONBLOCK
	slaveFlags  = unix.O_RDWR | unix.O_NOCTTY | unix.O_CLOEXEC
)

// childTerminalAttrs is read-only. On Linux, os.StartProcess copies it
// before supplying a per-child PidFD.
var childTerminalAttrs = syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

func openPollableMaster(fd int) (*os.File, error) {
	master := os.NewFile(uintptr(fd), "pty master")
	// Close can interrupt I/O only when Go can poll the master.
	if err := master.SetDeadline(time.Time{}); err != nil {
		_ = master.Close()
		return nil, err
	}
	return master, nil
}

func (t *terminal) start(ctx context.Context, name string, args []string, options Options) (_ *os.Process, err error) {
	path := name
	if filepath.Base(name) == name {
		resolved, err := exec.LookPath(name)
		if err != nil {
			return nil, err
		}
		path = resolved
		// An opted-in relative PATH entry was resolved in the parent.
		if options.Dir != "" && !filepath.IsAbs(path) {
			path, err = filepath.Abs(path)
			if err != nil {
				return nil, err
			}
		}
	}
	m, s, err := openPair()
	if err != nil {
		return nil, os.NewSyscallError("open PTY", err)
	}
	slave := os.NewFile(uintptr(s), "pty slave")
	defer func() { _ = slave.Close() }()
	if err := t.openMaster(m); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			t.discardMaster()
		}
	}()
	if err := t.resize(options.Size); err != nil {
		return nil, err
	}
	// StartProcess inherits the environment itself for a nil Env. Environ
	// prepares explicit entries and the implicit PWD override for Dir.
	var env []string
	if options.Env != nil || options.Dir != "" {
		cmd := exec.Cmd{Dir: options.Dir, Env: options.Env}
		env = cmd.Environ()
	}
	shortArgs := [8]string{name}
	argv := append(shortArgs[:1], args...)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	child, err := os.StartProcess(path, argv, &os.ProcAttr{
		Dir:   options.Dir,
		Env:   env,
		Files: []*os.File{slave, slave, slave},
		Sys:   &childTerminalAttrs,
	})
	if err != nil {
		return nil, err
	}
	t.masterStarted()
	return child, nil
}

func (t *terminal) resize(size Size) error {
	var ioctlErr error
	err := t.controlMaster(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{
			Col:    size.Cols,
			Row:    size.Rows,
			Xpixel: size.PixelWidth,
			Ypixel: size.PixelHeight,
		})
	})
	if err != nil {
		// RawConn.Control reports failure to acquire this file after close.
		return os.ErrClosed
	}
	return os.NewSyscallError("TIOCSWINSZ", ioctlErr)
}

func controlFile(master *os.File, fn func(uintptr)) error {
	conn, err := master.SyscallConn()
	if err != nil {
		return err
	}
	return conn.Control(fn)
}

func (*terminal) kill(child *os.Process) error {
	if err := child.Kill(); !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

// Linux reports a slave hangup as EIO rather than a zero-byte read.
func terminalEOF(err error) bool { return err != nil && errors.Is(err, unix.EIO) }
