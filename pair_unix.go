//go:build linux || dragonfly || freebsd || netbsd || solaris

package pty

import "golang.org/x/sys/unix"

func openPair() (int, int, error) {
	master, err := openMasterFD()
	if err != nil {
		return -1, -1, err
	}
	slave, err := openSlaveFD(master)
	if err != nil {
		_ = unix.Close(master)
		return -1, -1, err
	}
	return master, slave, nil
}
