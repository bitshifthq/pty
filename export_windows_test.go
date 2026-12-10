package pty

import (
	"errors"
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var peekNamedPipe = consoleDLL.NewProc("PeekNamedPipe")

func OutputQueueForTest(s *Session) (available, capacity uint32, err error) {
	raw, err := s.term.output.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	if controlErr := raw.Control(func(fd uintptr) {
		err = windows.GetNamedPipeInfo(windows.Handle(fd), nil, &capacity, nil, nil)
		if err != nil {
			return
		}
		ok, _, peekErr := peekNamedPipe.Call(fd, 0, 0, 0, uintptr(unsafe.Pointer(&available)), 0)
		if ok == 0 {
			err = peekErr
		}
	}); controlErr != nil {
		return 0, 0, controlErr
	}
	return available, capacity, err
}

func WritePendingForTest(s *Session, payload []byte, pending chan<- struct{}, timeout time.Duration) error {
	raw, err := s.term.input.SyscallConn()
	if err != nil {
		return err
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(event) }()

	// The low bit prevents Windows from sending this test request's completion
	// to Go's I/O completion port.
	operation := windows.Overlapped{HEvent: event | 1}
	var pin runtime.Pinner
	pin.Pin(&operation)
	pin.Pin(unsafe.SliceData(payload))
	defer pin.Unpin()
	if rawErr := raw.Write(func(fd uintptr) bool {
		handle := windows.Handle(fd)
		var written uint32
		err = windows.WriteFile(handle, payload, &written, &operation)
		if !errors.Is(err, windows.ERROR_IO_PENDING) {
			if err == nil {
				err = fmt.Errorf("writing %d bytes did not block", written)
			}
			return true
		}
		close(pending)
		status, waitErr := windows.WaitForSingleObject(event, uint32(timeout/time.Millisecond))
		if waitErr == nil && status == windows.WAIT_OBJECT_0 {
			err = windows.GetOverlappedResult(handle, &operation, &written, false)
			return true
		}
		// Keep the buffers pinned until the canceled write completes.
		cancelErr := windows.CancelIoEx(handle, &operation)
		completionErr := windows.GetOverlappedResult(handle, &operation, &written, true)
		err = fmt.Errorf("waiting for pending input write: %v",
			errors.Join(fmt.Errorf("unexpected wait status %d", status), waitErr, cancelErr, completionErr))
		return true
	}); rawErr != nil {
		return rawErr
	}
	return err
}

func ChildReapedForTest(s *Session) bool {
	if !s.waitMu.TryLock() {
		return false
	}
	defer s.waitMu.Unlock()
	return s.state != nil
}
