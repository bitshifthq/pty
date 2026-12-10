//go:build linux || (darwin && !ios) || dragonfly || freebsd || netbsd || openbsd || solaris

package pty_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/bitshifthq/pty"
)

func readExact(t testing.TB, r io.Reader, buf, expected []byte) {
	t.Helper()
	n, err := io.ReadFull(r, buf)
	if err != nil || !bytes.Equal(buf, expected) {
		t.Fatalf("read %d/%d bytes, match=%v, err=%v", n, len(expected), bytes.Equal(buf, expected), err)
	}
}

func TestLargeOutput(t *testing.T) {
	const blocks = 64
	s := testChild(t, pty.Options{}, "output", strconv.Itoa(len(testPayload)*blocks))
	in := bufio.NewReader(s)
	readToken(t, in, "ready\r\n")
	write(t, s, []byte("g"))
	buf := make([]byte, len(testPayload))
	for range blocks {
		readExact(t, in, buf, testPayload)
	}
	readToken(t, in, "done")
	write(t, s, []byte("q"))
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, in); err != nil {
		t.Fatal(err)
	}
}

func TestCloseUnblocksWrite(t *testing.T) {
	s := testChild(t, pty.Options{}, "hold-input")
	in := bufio.NewReader(s)
	readToken(t, in, "ready")
	buf := bytes.Repeat([]byte("x"), 2*1024*1024)
	type result struct {
		n   int
		err error
	}
	finished := make(chan result, 1)
	go func() {
		n, err := s.Write(buf)
		finished <- result{n, err}
	}()
	readToken(t, in, "input received")
	select {
	case early := <-finished:
		t.Fatalf("write returned before Close: %+v", early)
	default:
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	got := take(t, finished)
	if got.n <= 0 || got.n >= len(buf) || got.err == nil {
		t.Fatalf("blocked Write = %+v", got)
	}
	if _, err := s.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write after Close = %v", err)
	}
}

func TestLargeInput(t *testing.T) {
	const size = 64 * 1024
	s := testChild(t, pty.Options{}, "input", strconv.Itoa(size))
	in := bufio.NewReader(s)
	readToken(t, in, "ready\r\n")
	for range size / len(testPayload) {
		write(t, s, testPayload)
	}
	readToken(t, in, "done")
	write(t, s, []byte("q"))
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentReadWrite(t *testing.T) {
	s := testChild(t, pty.Options{}, "echo")
	in := bufio.NewReader(s)
	readToken(t, in, "ready\r\n")
	payload := append(bytes.Clone(testPayload), "pty-done"...)
	sent := make(chan error, 1)
	go func() {
		n, err := s.Write(payload)
		if err == nil && n != len(payload) {
			err = io.ErrShortWrite
		}
		sent <- err
	}()
	for i, want := range payload {
		got, err := in.ReadByte()
		// FreeBSD can emit BEL when the input queue fills, even in this raw mode.
		for runtime.GOOS == "freebsd" && err == nil && got == '\a' {
			got, err = in.ReadByte()
		}
		if err != nil || got != want {
			t.Fatalf("echo byte %d = %q, %v, want %q", i, got, err, want)
		}
	}
	if err := take(t, sent); err != nil {
		t.Fatal(err)
	}
}

func TestLargeReadBufferDeliversInteractiveOutput(t *testing.T) {
	s := testChild(t, pty.Options{}, "echo")
	in := bufio.NewReaderSize(s, 64*1024)
	readToken(t, in, "ready\r\n")
	var got [8]byte
	for i := range 4 {
		request := []byte{byte(i), 'i', 'n', 'p', 'u', 't', '\r', '\n'}
		write(t, s, request)
		readExact(t, in, got[:], request)
	}
}

func TestShortReadAfterExit(t *testing.T) {
	s := testChild(t, pty.Options{}, "empty")
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	var buf [8]byte
	if n, err := s.Read(buf[:]); n != 0 || err != io.EOF {
		t.Fatalf("Read after exit = %d, %v, want 0, EOF", n, err)
	}
}

func TestReadFinalOutputDuringWait(t *testing.T) {
	s := testChild(t, pty.Options{}, "final-output")
	waited := make(chan error, 1)
	go func() {
		_, err := s.Wait()
		waited <- err
	}()
	readExact(t, s, make([]byte, len(testPayload)), testPayload)
	var extra [1]byte
	if n, err := s.Read(extra[:]); n != 0 || err != io.EOF {
		t.Fatalf("read after final output = %d, %v, want 0, EOF", n, err)
	}
	if err := take(t, waited); err != nil {
		t.Fatal(err)
	}
}

func TestCloseWakesReadAfterShortReply(t *testing.T) {
	for _, test := range []struct {
		name        string
		peers, size int
	}{
		{"single/small", 1, 8},
		{"single/large", 1, 64 * 1024},
		{"concurrent/small", 4, 8},
		{"concurrent/large", 4, 64 * 1024},
	} {
		t.Run(test.name, func(t *testing.T) {
			sessions := make([]*pty.Session, test.peers)
			for i := range sessions {
				sessions[i] = testChild(t, pty.Options{}, "idle")
				readToken(t, bufio.NewReader(sessions[i]), "ready\r\n")
			}
			done := make(chan error, test.peers)
			for _, s := range sessions {
				go func() {
					n, err := s.Read(make([]byte, test.size))
					if n != 0 {
						err = errors.New("idle child produced unexpected output")
					}
					done <- err
				}()
			}
			select {
			case err := <-done:
				t.Fatalf("idle read completed before Close: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			closed := make(chan error, test.peers)
			for _, s := range sessions {
				go func() { closed <- s.Close() }()
			}
			for range sessions {
				if err := take(t, closed); err != nil {
					t.Error(err)
				}
				if err := take(t, done); !errors.Is(err, os.ErrClosed) && err != io.EOF {
					t.Errorf("Read after concurrent Close = %v", err)
				}
			}
		})
	}
}
