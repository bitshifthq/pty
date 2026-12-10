//go:build freebsd || dragonfly

package pty

import (
	"syscall"
	"unsafe"
)

func deviceName(fd int, arg unsafe.Pointer, size uintptr) error {
	// FIODGNAME uses _IOW('f', 120, struct fiodgname_arg).
	req := uintptr(0x80000000) | size<<16 | 'f'<<8 | 120
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}
