package pty

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type terminal struct {
	input  *os.File
	output *os.File

	mu           sync.Mutex // Guards console and keeps it alive during resize.
	console      windows.Handle
	consoleClose sync.Once
	consoleErr   error
	legacy       *consoleExitWatch
}

const server2019Build = 17763

var (
	consoleDLL           = windows.NewLazySystemDLL("kernel32.dll")
	createPseudoConsole  = consoleDLL.NewProc("CreatePseudoConsole")
	releasePseudoConsole = consoleDLL.NewProc("ReleasePseudoConsole")
	compareObjectHandles = windows.NewLazySystemDLL("kernelbase.dll").NewProc("CompareObjectHandles")
	legacyConsoleBuild   = sync.OnceValue(func() uint32 {
		if runtime.GOARCH != "amd64" || releasePseudoConsole.Find() == nil {
			return 0
		}
		version := windows.RtlGetVersion()
		const workstation = 1 // VER_NT_WORKSTATION
		if version.BuildNumber == 20348 ||
			(version.BuildNumber == server2019Build && version.ProductType != workstation) {
			return version.BuildNumber
		}
		return 0
	})
)

type consoleExitWatch struct {
	process windows.Handle
	stop    windows.Handle
	done    chan struct{}
	err     error
}

func (term *terminal) start(ctx context.Context, name string, args []string, options Options) (_ *os.Process, err error) {
	cmd := exec.Command(name, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir, cmd.Env = options.Dir, options.Env
	if cmd.Path == "" {
		return nil, errors.New("pty: empty command name")
	}
	if createPseudoConsole.Find() != nil {
		return nil, ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			if closeErr := term.close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()

	in, input, err := consolePipe(windows.PIPE_ACCESS_INBOUND, windows.GENERIC_WRITE)
	if err != nil {
		return nil, os.NewSyscallError("create ConPTY input pipe", err)
	}
	term.input = input
	defer func() { _ = windows.CloseHandle(in) }()

	out, output, err := consolePipe(windows.PIPE_ACCESS_OUTBOUND, windows.GENERIC_READ)
	if err != nil {
		return nil, os.NewSyscallError("create ConPTY output pipe", err)
	}
	term.output = output
	defer func() { _ = windows.CloseHandle(out) }()

	if err := windows.CreatePseudoConsole(coords(options.Size), in, out, 0, &term.console); err != nil {
		return nil, os.NewSyscallError("CreatePseudoConsole", err)
	}
	if releasePseudoConsole.Find() != nil && legacyConsoleBuild() != server2019Build {
		stop, err := windows.CreateEvent(nil, 1, 0, nil)
		if err != nil {
			return nil, os.NewSyscallError("create ConPTY exit watch", err)
		}
		term.legacy = &consoleExitWatch{stop: stop, done: make(chan struct{})}
	}
	child, err := startConsoleProcess(ctx, cmd, term.console, term.legacy)
	if err != nil {
		if term.legacy != nil {
			err = errors.Join(err, windows.CloseHandle(term.legacy.stop))
			term.legacy = nil
		}
		return nil, err
	}
	if term.legacy != nil {
		go term.closeConsoleOnExit()
		return child, nil
	}
	// Let the output pipe reach EOF when the last console client detaches.
	// ClosePseudoConsole is still needed to free the HPCON.
	if releaseErr := releaseConsoleReference(term.console); releaseErr != nil {
		if killErr := term.kill(child); killErr != nil {
			return nil, errors.Join(releaseErr, killErr, child.Release())
		}
		if _, waitErr := child.Wait(); waitErr != nil {
			return nil, errors.Join(releaseErr, waitErr, child.Release())
		}
		return nil, releaseErr
	}
	return child, nil
}

func (t *terminal) closeConsoleOnExit() {
	watch := t.legacy
	defer close(watch.done)
	event, err := windows.WaitForMultipleObjects([]windows.Handle{watch.process, watch.stop}, false, windows.INFINITE)
	watch.err = errors.Join(os.NewSyscallError("wait for ConPTY child", err), windows.CloseHandle(watch.process))
	if err == nil && event == windows.WAIT_OBJECT_0+1 {
		return
	}
	// Legacy ConPTY keeps its output pipe open after the child exits. Close
	// the console while the caller drains output so its reader can reach EOF.
	_ = t.closeConsole() // Close reports the stored console cleanup error.
}

var pipeSecurity = sync.OnceValues(func() (*windows.SECURITY_DESCRIPTOR, error) {
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;" + tokenUser.User.Sid.String() + ")")
})

// Conhost uses a synchronous pipe end. The end owned by Go is overlapped
// so Read and Write can park in the runtime poller and wake on Close.
func consolePipe(direction, access uint32) (_ windows.Handle, _ *os.File, err error) {
	descriptor, err := pipeSecurity()
	if err != nil {
		return 0, nil, err
	}
	name, err := windows.UTF16PtrFromString(`\\.\pipe\go-pty-` + rand.Text())
	if err != nil {
		return 0, nil, err
	}
	security := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	}
	const pipeBuffer = 16 * 1024
	server, err := windows.CreateNamedPipe(name, direction|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_REJECT_REMOTE_CLIENTS, 1, pipeBuffer, pipeBuffer, 0, &security)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		if err != nil {
			_ = windows.CloseHandle(server)
		}
	}()
	client, err := windows.CreateFile(name, access, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return 0, nil, err
	}
	if err = windows.ConnectNamedPipe(server, nil); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		_ = windows.CloseHandle(client)
		return 0, nil, err
	}
	file := os.NewFile(uintptr(client), "ConPTY pipe")
	if err = file.SetDeadline(time.Time{}); err != nil {
		_ = file.Close()
		return 0, nil, err
	}
	return server, file, nil
}

func startConsoleProcess(ctx context.Context, cmd *exec.Cmd, console windows.Handle, watch *consoleExitWatch) (_ *os.Process, err error) {
	path := cmd.Path
	name := cmd.Args[0]
	// A bare name was already resolved against the parent's PATH.
	if cmd.Dir != "" && filepath.Base(name) != name && filepath.VolumeName(path) == "" && !os.IsPathSeparator(path[0]) {
		path = filepath.Join(cmd.Dir, path)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// CreateProcess does not run command scripts. Resolve executable
	// extensions for explicit relative paths the way LookPath does.
	if filepath.Ext(path) == "" {
		path, err = exec.LookPath(path)
		if err != nil {
			return nil, err
		}
	}
	app, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	line, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(cmd.Args))
	if err != nil {
		return nil, err
	}
	var dir *uint16
	if cmd.Dir != "" {
		dir, err = windows.UTF16PtrFromString(cmd.Dir)
		if err != nil {
			return nil, err
		}
	}
	env := utf16.Encode([]rune(strings.Join(cmd.Environ(), "\x00") + "\x00\x00"))

	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, os.NewSyscallError("InitializeProcThreadAttributeList", err)
	}
	defer attrs.Delete()
	// This attribute takes the HPCON pointer itself. Other attributes
	// can take the address of a value.
	pointer := *(*unsafe.Pointer)(unsafe.Pointer(&console))
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, pointer, unsafe.Sizeof(console)); err != nil {
		return nil, os.NewSyscallError("UpdateProcThreadAttribute", err)
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	// With null standard handles, Windows attaches all three streams to the
	// pseudoconsole even if the parent has redirected standard handles.
	si.Flags = windows.STARTF_USESTDHANDLES
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT)
	var pi windows.ProcessInformation
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := windows.CreateProcess(app, line, nil, nil, false, flags, &env[0], dir, &si.StartupInfo, &pi); err != nil {
		return nil, &os.PathError{Op: "CreateProcess", Path: path, Err: err}
	}
	_ = windows.CloseHandle(pi.Thread)
	// Keep the original handle until Go opens its own so the PID cannot be
	// recycled. The legacy watcher needs this handle independently of Wait.
	defer func() {
		if err == nil && watch != nil {
			watch.process = pi.Process
		} else {
			_ = windows.CloseHandle(pi.Process)
		}
	}()
	child, err := os.FindProcess(int(pi.ProcessId))
	if err != nil {
		if killErr := windows.TerminateProcess(pi.Process, 1); killErr != nil && !processExited(pi.Process) {
			return nil, errors.Join(err, os.NewSyscallError("TerminateProcess", killErr))
		}
		if _, waitErr := windows.WaitForSingleObject(pi.Process, windows.INFINITE); waitErr != nil {
			return nil, errors.Join(err, os.NewSyscallError("WaitForSingleObject", waitErr))
		}
		return nil, err
	}
	return child, nil
}

func coords(size Size) windows.Coord {
	return windows.Coord{X: int16(size.Cols), Y: int16(size.Rows)}
}

func (t *terminal) resize(size Size) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.console == 0 {
		return os.ErrClosed
	}
	return os.NewSyscallError("ResizePseudoConsole", windows.ResizePseudoConsole(t.console, coords(size)))
}

func (t *terminal) read(p []byte) (int, error)  { return t.output.Read(p) }
func (t *terminal) write(p []byte) (int, error) { return t.input.Write(p) }

func (*terminal) kill(child *os.Process) error {
	err := child.Kill()
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// TerminateProcess can return access denied after a natural exit.
		var exited bool
		if handleErr := child.WithHandle(func(handle uintptr) {
			exited = processExited(windows.Handle(handle))
		}); handleErr != nil {
			// A concurrent Wait may have released the handle.
			err = child.Kill()
		} else if exited {
			return nil
		}
	}
	// Go reports EINVAL when Wait has released the process handle.
	if err == syscall.EINVAL || errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func processExited(handle windows.Handle) bool {
	// The exit code can be visible before the handle is signaled. A child
	// can also exit with STILL_ACTIVE, so confirm that case by waiting.
	const stillActive = 259
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err == nil && code != stillActive {
		return true
	}
	state, err := windows.WaitForSingleObject(handle, 0)
	return err == nil && state == windows.WAIT_OBJECT_0
}

func (t *terminal) close() error {
	// Disconnect the channels before closing HPCON so pending console
	// output cannot hold up teardown.
	var outputErr, inputErr error
	if t.output != nil {
		outputErr = t.output.Close()
	}
	if t.input != nil {
		inputErr = t.input.Close()
	}
	var watchErr error
	if watch := t.legacy; watch != nil {
		if err := windows.SetEvent(watch.stop); err != nil {
			watchErr = os.NewSyscallError("stop ConPTY exit watch", err)
		} else {
			<-watch.done
			watchErr = errors.Join(watch.err, windows.CloseHandle(watch.stop))
		}
	}
	return errors.Join(outputErr, inputErr, watchErr, t.closeConsole())
}

func (t *terminal) closeConsole() error {
	t.consoleClose.Do(func() {
		t.mu.Lock()
		console := t.console
		t.console = 0
		t.mu.Unlock()
		if console != 0 {
			t.consoleErr = closeWindowsConsole(console)
		}
	})
	return t.consoleErr
}

/*
The legacy Windows ConPTY code adapts the PseudoConsole handle layout and
ConptyReleasePseudoConsole reference release from Microsoft Terminal.
https://github.com/microsoft/terminal/blob/c4fbb58f69b0a5cc86c245505311d0a0b3cc1399/src/winconpty/winconpty.h
https://github.com/microsoft/terminal/blob/c4fbb58f69b0a5cc86c245505311d0a0b3cc1399/src/winconpty/winconpty.cpp

The upstream discussion explains when to use the legacy implementation.
https://github.com/microsoft/terminal/discussions/19112

Copyright (c) Microsoft Corporation. All rights reserved.

MIT License

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED *AS IS*, WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

type legacyConsoleHandles struct {
	signal    windows.Handle
	reference windows.Handle
	process   windows.Handle
}

func legacyConsoleMembers(console windows.Handle) *legacyConsoleHandles {
	pointer := *(*unsafe.Pointer)(unsafe.Pointer(&console))
	return (*legacyConsoleHandles)(pointer)
}

func releaseConsoleReference(console windows.Handle) error {
	if legacyConsoleBuild() != server2019Build {
		hr, _, _ := releasePseudoConsole.Call(uintptr(console))
		if int32(hr) < 0 {
			return os.NewSyscallError("ReleasePseudoConsole", windows.Errno(uint32(hr)))
		}
		return nil
	}
	// Closing only the parent's ConDrv reference lets conhost flush its final
	// paint and close the output pipe when the last client detaches. Forcing
	// ClosePseudoConsole at child exit can cut that paint short.
	// This uses the private HPCON layout verified on Server 2019 x64 (17763)
	// without ReleasePseudoConsole. The layout is covered by maintainer
	// compatibility guidance, outside the public API contract.
	// Leonard Hecker: https://github.com/microsoft/terminal/discussions/19112
	// Upstream release behavior: https://github.com/microsoft/terminal/pull/14544
	handles := legacyConsoleMembers(console)
	if _, err := windows.GetProcessId(handles.process); err != nil {
		return os.NewSyscallError("validate legacy ConPTY process handle", err)
	}
	if handles.reference == 0 || handles.reference == windows.InvalidHandle ||
		handles.reference == handles.signal || handles.reference == handles.process {
		return errors.New("pty: invalid legacy ConPTY reference handle")
	}
	if err := windows.CloseHandle(handles.reference); err != nil {
		return os.NewSyscallError("release legacy ConPTY reference", err)
	}
	handles.reference = 0
	return nil
}

func closeWindowsConsole(console windows.Handle) error {
	if legacyConsoleBuild() == 0 {
		windows.ClosePseudoConsole(console)
		return nil
	}
	// These legacy server builds leave the conhost process handle open.
	// The opaque HPCON layout below is specific to the verified builds.
	host := legacyConsoleMembers(console).process
	if _, err := windows.GetProcessId(host); err != nil {
		windows.ClosePseudoConsole(console)
		return os.NewSyscallError("validate legacy ConPTY process handle", err)
	}
	if err := compareObjectHandles.Find(); err != nil {
		windows.ClosePseudoConsole(console)
		return err
	}
	process := windows.CurrentProcess()
	var reference windows.Handle
	if err := windows.DuplicateHandle(process, host, process, &reference, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		windows.ClosePseudoConsole(console)
		return os.NewSyscallError("duplicate legacy ConPTY process handle", err)
	}
	windows.ClosePseudoConsole(console)
	// A patched system can close or recycle the original handle in the call.
	var err error
	if same, _, _ := compareObjectHandles.Call(uintptr(host), uintptr(reference)); same != 0 {
		err = windows.CloseHandle(host)
	}
	return errors.Join(err, windows.CloseHandle(reference))
}

func terminalEOF(err error) bool {
	return err != nil && errors.Is(err, windows.ERROR_BROKEN_PIPE)
}
