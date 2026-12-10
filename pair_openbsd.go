package pty

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openPair() (master, slave int, err error) {
	allocator, err := unix.Open("/dev/ptm", slaveFlags, 0)
	if err != nil {
		return -1, -1, err
	}
	defer func() { _ = unix.Close(allocator) }()

	// PTMGET returns two descriptors without close-on-exec. Protect them
	// from concurrent Go forks until both flags have been set.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	var pair struct {
		master, slave int32
		names         [2][16]byte
	}
	const ptmget = 0x40287401
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(allocator), ptmget,
		uintptr(unsafe.Pointer(&pair)))
	if errno != 0 {
		return -1, -1, errno
	}
	master, slave = int(pair.master), int(pair.slave)
	defer func() {
		if err != nil {
			_ = unix.Close(master)
			_ = unix.Close(slave)
		}
	}()
	for _, fd := range [...]int{master, slave} {
		if _, err = unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
			return master, slave, err
		}
	}
	err = unix.SetNonblock(master, true)
	return master, slave, err
}
