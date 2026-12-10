package pty

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openMasterFD() (int, error) {
	fd, _, errno := syscall.Syscall(syscall.SYS_POSIX_OPENPT, unix.O_RDWR|unix.O_CLOEXEC, 0, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

func openSlaveFD(master int) (int, error) {
	if err := unix.SetNonblock(master, true); err != nil {
		return -1, err
	}

	var name [64]byte
	arg := struct {
		length int32
		name   *byte
	}{int32(len(name)), &name[0]}
	if err := deviceName(master, unsafe.Pointer(&arg), unsafe.Sizeof(arg)); err != nil {
		return -1, err
	}
	return unix.Open("/dev/"+unix.ByteSliceToString(name[:]), slaveFlags, 0)
}
