//go:build linux || (darwin && !ios) || dragonfly || freebsd || netbsd || openbsd || solaris || windows

package pty_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strconv"
)

var testPayload = bytes.Repeat([]byte("0123456789abcdef"), 2048)

const echoBulkBlockSize = 4 * 1024

func childEchoDuringOutput(args []string) error {
	count, err := strconv.Atoi(args[0])
	if err != nil {
		return err
	}
	loaded, err := strconv.ParseBool(args[1])
	if err != nil {
		return err
	}
	if _, err := io.WriteString(os.Stdout, "ready\r\n"); err != nil {
		return err
	}

	type request struct {
		sequence uint64
		err      error
	}
	requests := make(chan request, 1)
	go func() {
		var input [8]byte
		for want := range count {
			_, err := io.ReadFull(os.Stdin, input[:])
			sequence := binary.LittleEndian.Uint64(input[:])
			if err == nil && sequence != uint64(want) {
				err = fmt.Errorf("echo input sequence %d, want %d", sequence, want)
			}
			requests <- request{sequence: sequence, err: err}
			if err != nil {
				return
			}
		}
	}()

	var bulk [9 + echoBulkBlockSize]byte
	bulk[0] = 'B'
	copy(bulk[9:], testPayload[:echoBulkBlockSize])
	var reply [9]byte
	reply[0] = 'E'
	var bulkSequence uint64
	for echoed := 0; echoed < count; {
		var req request
		if loaded {
			select {
			case req = <-requests:
			default:
				binary.LittleEndian.PutUint64(bulk[1:9], bulkSequence)
				if _, err := os.Stdout.Write(bulk[:]); err != nil {
					return err
				}
				bulkSequence++
				continue
			}
		} else {
			req = <-requests
		}
		if req.err != nil {
			return req.err
		}
		binary.LittleEndian.PutUint64(reply[1:], req.sequence)
		if _, err := os.Stdout.Write(reply[:]); err != nil {
			return err
		}
		echoed++
	}
	// Keep the terminal attached until the parent has read its last reply.
	var ack [1]byte
	_, err = io.ReadFull(os.Stdin, ack[:])
	return err
}

func childTransfer(args []string) error {
	if _, err := os.Stdout.Write([]byte("ready\r\n")); err != nil {
		return err
	}
	if args[0] == "echo" {
		var packet [8]byte
		for {
			if _, err := io.ReadFull(os.Stdin, packet[:]); err != nil {
				return err
			}
			if _, err := os.Stdout.Write(packet[:]); err != nil {
				return err
			}
		}
	}

	left, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil {
		return err
	}
	if args[0] == "output" {
		var start [1]byte
		if _, err := io.ReadFull(os.Stdin, start[:]); err != nil {
			return err
		}
	}
	var buf [32 * 1024]byte
	for left > 0 {
		n := int(min(left, int64(len(testPayload))))
		if args[0] == "output" {
			_, err = os.Stdout.Write(testPayload[:n])
		} else {
			_, err = io.ReadFull(os.Stdin, buf[:n])
			if err == nil && !bytes.Equal(buf[:n], testPayload[:n]) {
				err = fmt.Errorf("input mismatch with %d bytes remaining", left)
			}
		}
		if err != nil {
			return err
		}
		left -= int64(n)
	}
	if _, err = io.WriteString(os.Stdout, "done"); err != nil {
		return err
	}
	// Keep the peer attached until the reader verifies the tail.
	var ack [1]byte
	_, err = io.ReadFull(os.Stdin, ack[:])
	return err
}
