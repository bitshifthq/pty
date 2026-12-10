//go:build solaris

package pty

import (
	"errors"
	"os"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openMasterFD() (int, error) { return unix.Open("/dev/ptmx", masterFlags, 0) }

func openSlaveFD(master int) (int, error) {
	const (
		unlock  = 'P'<<8 | 2
		ttyMode = 'P'<<8 | 3
		owner   = 'P'<<8 | 5
	)
	var status unix.Stat_t
	if err := unix.Fstat(master, &status); err != nil {
		return -1, err
	}
	ids := [2]uint32{uint32(os.Getuid()), uint32(os.Getgid())}
	request := unix.Strioctl{Cmd: owner, Len: int32(unsafe.Sizeof(ids)), Dp: (*int8)(unsafe.Pointer(&ids))}
	if _, err := unix.IoctlSetStrioctlRetInt(master, unix.I_STR, &request); err != nil {
		return -1, err
	}
	if _, err := unix.IoctlSetStrioctlRetInt(master, unix.I_STR, &unix.Strioctl{Cmd: unlock}); err != nil {
		return -1, err
	}
	_, modeErr := unix.IoctlSetStrioctlRetInt(master, unix.I_STR, &unix.Strioctl{Cmd: ttyMode})
	if modeErr != nil && !errors.Is(modeErr, unix.EINVAL) {
		return -1, modeErr
	}

	slave, err := unix.Open("/dev/pts/"+strconv.FormatUint(uint64(unix.Minor(status.Rdev)), 10), slaveFlags, 0)
	if err != nil {
		return -1, err
	}
	// Solaris can reject PTSSTTY while still providing terminal modules
	// on open. Check the slave before accepting that result.
	if modeErr != nil {
		if _, err := unix.IoctlGetTermios(slave, unix.TCGETS); err != nil {
			_ = unix.Close(slave)
			return -1, errors.Join(modeErr, err)
		}
	}
	return slave, nil
}
