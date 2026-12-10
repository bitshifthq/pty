//go:build (linux && !android) || (darwin && !ios)

package pty_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"testing"

	"github.com/bitshifthq/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const resizeTestInputBlocks = 16

func TestResizeNotifiesForegroundChild(t *testing.T) {
	explicit := pty.Size{Cols: 91, Rows: 29, PixelWidth: 910, PixelHeight: 580}
	for _, tt := range []struct {
		name     string
		peers    int
		initial  pty.Size
		wantSize pty.Size
	}{
		{name: "default", wantSize: pty.Size{Cols: 80, Rows: 24}},
		{
			name:     "pixels with default cells",
			initial:  pty.Size{PixelWidth: 640},
			wantSize: pty.Size{Cols: 80, Rows: 24, PixelWidth: 640},
		},
		{name: "explicit with idle peers", peers: 3, initial: explicit, wantSize: explicit},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for range tt.peers {
				testChild(t, pty.Options{}, "idle")
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
			t.Cleanup(cancel)
			s, err := pty.Start(ctx, exe, []string{"-test.run=^TestResizeSignalChild$", "--", "resize-signal"},
				pty.Options{Env: childEnv(), Size: tt.initial})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			})

			checkSize := func(want pty.Size) {
				t.Helper()
				var got pty.Size
				if err := binary.Read(s, binary.LittleEndian, &got); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("child reports size %+v, want %+v", got, want)
				}
			}
			resizeAndCheck := func(size pty.Size) {
				t.Helper()
				if err := s.Resize(size); err != nil {
					t.Fatal(err)
				}
				checkSize(size)
			}

			checkSize(tt.wantSize)
			written := make(chan error, 1)
			go func() {
				for range resizeTestInputBlocks {
					n, err := s.Write(testPayload)
					if err != nil {
						written <- err
						return
					}
					if n != len(testPayload) {
						written <- io.ErrShortWrite
						return
					}
				}
				written <- nil
			}()
			resizeAndCheck(pty.Size{
				Cols: tt.wantSize.Cols, Rows: tt.wantSize.Rows,
				PixelWidth: 65535, PixelHeight: 65534,
			})
			for i := range uint16(32) {
				resizeAndCheck(pty.Size{
					Cols: 100 + i, Rows: 30 + i,
					PixelWidth: 800 + i, PixelHeight: 600 + i,
				})
			}
			resizeAndCheck(pty.Size{Cols: 131, Rows: 61})
			if err := take(t, written); err != nil {
				t.Fatal(err)
			}
			write(t, s, []byte{'q'})
			if _, err := s.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestResizeSignalChild(t *testing.T) {
	if os.Args[len(os.Args)-1] != "resize-signal" {
		return
	}
	if err := runResizeSignalChild(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func runResizeSignalChild() error {
	fd := int(os.Stdin.Fd())
	if _, err := term.MakeRaw(fd); err != nil {
		return err
	}
	foreground, err := terminalForegroundGroup(fd)
	if err != nil {
		return err
	}
	if foreground != unix.Getpgrp() {
		return errors.New("child is not in the terminal's foreground process group")
	}
	notifications := make(chan os.Signal, 1)
	signal.Notify(notifications, unix.SIGWINCH)
	defer signal.Stop(notifications)

	report := func() error {
		size, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
		if err != nil {
			return err
		}
		return binary.Write(os.Stdout, binary.LittleEndian, pty.Size{
			Cols: size.Col, Rows: size.Row, PixelWidth: size.Xpixel, PixelHeight: size.Ypixel,
		})
	}
	if err := report(); err != nil {
		return err
	}
	inputDone := make(chan error, 1)
	go func() { inputDone <- readResizeTestInput() }()
	for {
		select {
		case <-notifications:
			if err := report(); err != nil {
				return err
			}
		case err := <-inputDone:
			return err
		}
	}
}

func readResizeTestInput() error {
	buf := make([]byte, len(testPayload))
	for i := range resizeTestInputBlocks {
		if _, err := io.ReadFull(os.Stdin, buf); err != nil {
			return err
		}
		if !bytes.Equal(buf, testPayload) {
			return fmt.Errorf("input block %d is corrupt", i)
		}
	}
	if _, err := io.ReadFull(os.Stdin, buf[:1]); err != nil {
		return err
	}
	if buf[0] != 'q' {
		return fmt.Errorf("unexpected final input %q", buf[0])
	}
	return nil
}
