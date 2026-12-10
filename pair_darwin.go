//go:build !ios

package pty

import (
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// XNU's EREDRIVEOPEN is -6, sign-extended into syscall.Errno.
const errRedriveOpen = syscall.Errno(^uintptr(5))

// Concurrent master opens can expose Darwin's internal open retry error.
var ptmxOpenMu sync.Mutex

func openPair() (master, slave int, err error) {
	// A process outside this mutex can still race the allocation.
	for range 2 {
		ptmxOpenMu.Lock()
		master, err = unix.Open("/dev/ptmx", masterFlags, 0)
		ptmxOpenMu.Unlock()
		if err != errRedriveOpen {
			break
		}
	}
	if err != nil {
		return -1, -1, err
	}
	defer func() {
		if err != nil {
			_ = unix.Close(master)
		}
	}()

	if err = unix.IoctlSetInt(master, unix.TIOCPTYGRANT, 0); err != nil {
		return master, -1, err
	}
	if err = unix.IoctlSetInt(master, unix.TIOCPTYUNLK, 0); err != nil {
		return master, -1, err
	}
	var name [128]byte // TIOCPTYGNAME's encoded argument size.
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(master), unix.TIOCPTYGNAME,
		uintptr(unsafe.Pointer(&name)))
	if errno != 0 {
		return master, -1, errno
	}
	slave, err = unix.Open(unix.ByteSliceToString(name[:]), slaveFlags, 0)
	return master, slave, err
}
