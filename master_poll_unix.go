//go:build android || dragonfly || freebsd || netbsd || openbsd || solaris

package pty

import "os"

type terminal struct {
	master *os.File
}

func (t *terminal) openMaster(fd int) error {
	master, err := openPollableMaster(fd)
	t.master = master
	return err
}
func (t *terminal) discardMaster()                       { _ = t.master.Close() }
func (t *terminal) masterStarted()                       {}
func (t *terminal) controlMaster(fn func(uintptr)) error { return controlFile(t.master, fn) }
func (t *terminal) read(p []byte) (int, error)           { return t.master.Read(p) }
func (t *terminal) write(p []byte) (int, error)          { return t.master.Write(p) }
func (t *terminal) close() error                         { return t.master.Close() }
