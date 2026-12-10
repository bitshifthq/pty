package pty

import "golang.org/x/sys/unix"

func openMasterFD() (int, error) { return unix.Open("/dev/ptmx", masterFlags, 0) }

func openSlaveFD(master int) (int, error) {
	if err := unix.IoctlSetPointerInt(master, unix.TIOCSPTLCK, 0); err != nil {
		return -1, err
	}
	// TIOCGPTPEER takes open flags and returns a descriptor from the
	// same devpts instance as the master.
	slave, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(master), unix.TIOCGPTPEER, slaveFlags)
	if errno != 0 {
		return -1, errno
	}
	return int(slave), nil
}
