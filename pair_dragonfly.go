package pty

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openMasterFD() (int, error) { return unix.Open("/dev/ptmx", masterFlags, 0) }

func openSlaveFD(master int) (int, error) {
	var name [64]byte
	arg := struct {
		name   *byte
		length uint32
	}{&name[0], uint32(len(name))}
	if err := deviceName(master, unsafe.Pointer(&arg), unsafe.Sizeof(arg)); err != nil {
		return -1, err
	}
	number, ok := strings.CutPrefix(unix.ByteSliceToString(name[:]), "ptm/")
	if !ok {
		return -1, unix.ENODEV
	}
	return unix.Open("/dev/pts/"+number, slaveFlags, 0)
}
