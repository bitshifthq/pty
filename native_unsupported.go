//go:build !linux && (!darwin || ios) && !dragonfly && !freebsd && !netbsd && !openbsd && !solaris && !windows

package pty

import (
	"context"
	"os"
)

type terminal struct{}

func (*terminal) start(context.Context, string, []string, Options) (*os.Process, error) {
	return nil, ErrUnsupported
}

func (*terminal) read([]byte) (int, error)  { return 0, ErrUnsupported }
func (*terminal) write([]byte) (int, error) { return 0, ErrUnsupported }
func (*terminal) resize(Size) error         { return ErrUnsupported }
func (*terminal) close() error              { return ErrUnsupported }
func (*terminal) kill(*os.Process) error    { return ErrUnsupported }
func terminalEOF(error) bool                { return false }
