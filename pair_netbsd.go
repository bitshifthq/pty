package pty

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

func openMasterFD() (int, error) { return unix.Open("/dev/ptmx", masterFlags, 0) }

func openSlaveFD(master int) (int, error) {
	if err := unix.IoctlSetInt(master, unix.TIOCGRANTPT, 0); err != nil {
		return -1, err
	}
	// NetBSD retains a compatibility request with 16-byte names. Use the
	// request whose size matches the current struct's PATH_MAX arrays.
	const tiocptsname = uint(0x40007448 | unsafe.Sizeof(unix.Ptmget{})<<16)
	pair, err := unix.IoctlGetPtmget(master, tiocptsname)
	if err != nil {
		return -1, err
	}
	return unix.Open(unix.ByteSliceToString(pair.Sn[:]), slaveFlags, 0)
}
