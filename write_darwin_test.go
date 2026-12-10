//go:build !ios

package pty

import (
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestPollableCloseWakesWriteWaitingForEntry(t *testing.T) {
	pt, closeMaster := newPollablePair(t)
	peer, _ := newPollablePair(t)

	select {
	case darwinWriteEntry <- struct{}{}:
		defer func() { <-darwinWriteEntry }()
	default:
		t.Fatal("could not reserve unrelated write permit")
	}

	type result struct {
		n   int
		err error
	}
	const size = 65
	write := func(pt *terminal) <-chan result {
		done := make(chan result, 1)
		go func() {
			n, err := pt.write(make([]byte, size))
			done <- result{n, err}
		}()
		return done
	}
	wrote := write(pt)

	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for pt.writeWake.Load() == nil {
		select {
		case r := <-wrote:
			t.Fatalf("Write returned before Close = %d, %v", r.n, r.err)
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("Write did not wait for the occupied permit")
		}
	}

	closed := make(chan error, 1)
	go func() { closed <- closeMaster() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close = %v", err)
		}
	case <-deadline.C:
		t.Fatal("Close waited for an unrelated write permit")
	}
	select {
	case r := <-wrote:
		if r.n != 0 || !errors.Is(r.err, os.ErrClosed) {
			t.Fatalf("Write after Close = %d, %v, want 0 and os.ErrClosed", r.n, r.err)
		}
	case <-deadline.C:
		t.Fatal("Write stayed blocked after Close")
	}

	select {
	case r := <-write(peer):
		if r.n != size || r.err != nil {
			t.Fatalf("Write on the remaining master = %d, %v, want %d, nil", r.n, r.err, size)
		}
	case <-deadline.C:
		t.Fatal("Write on the remaining master waited for an unrelated permit")
	}
}

func testWriteEntry(t *testing.T, run func(*testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		entry, short, grant := darwinWriteEntry, darwinShortWriteEntry, darwinWriteGrant
		darwinWriteEntry, darwinShortWriteEntry = make(chan struct{}, 1), make(chan struct{})
		darwinWriteGrant = writeGrantFIFO
		defer func() {
			darwinWriteEntry, darwinShortWriteEntry, darwinWriteGrant = entry, short, grant
		}()
		if !new(terminal).acquireWriteEntry(false) {
			t.Fatal("initial permit was unavailable")
		}
		run(t)
	})
}

func TestDarwinShortWriteHandoffOrder(t *testing.T) {
	testWriteEntry(t, func(t *testing.T) {
		type holder struct {
			name  string
			grant writeGrant
		}
		order := make(chan holder, 5)
		queue := func(name string, short bool) {
			go func() {
				if new(terminal).acquireWriteEntry(short) {
					order <- holder{name: name, grant: darwinWriteGrant}
					releaseWriteEntry()
				}
			}()
			synctest.Wait()
		}
		queue("oldest bulk", false)
		queue("first short", true)
		queue("second short", true)
		queue("second bulk", false)
		queue("newest bulk", false)

		releaseWriteEntry()
		synctest.Wait()
		for _, want := range []holder{
			{"first short", writeGrantShortHandoff},
			{"oldest bulk", writeGrantAfterShortHandoff},
			{"second short", writeGrantShortHandoff},
			{"second bulk", writeGrantAfterShortHandoff},
			{"newest bulk", writeGrantFIFO},
		} {
			select {
			case got := <-order:
				if got != want {
					t.Fatalf("next write permit was %+v, want %+v", got, want)
				}
			default:
				t.Fatalf("write permit never went to %s", want.name)
			}
		}
	})
}

func TestDarwinClosedShortWriterReturnsPermit(t *testing.T) {
	testWriteEntry(t, func(t *testing.T) {
		bulk := make(chan bool, 1)
		go func() {
			acquired := new(terminal).acquireWriteEntry(false)
			bulk <- acquired
			if acquired {
				releaseWriteEntry()
			}
		}()
		synctest.Wait()

		shortWriter := new(terminal)
		stop := shortWriter.openWriteStop()
		short := make(chan bool, 1)
		go func() {
			acquired := shortWriter.acquireWriteEntry(true)
			short <- acquired
			if acquired {
				releaseWriteEntry()
			}
		}()
		synctest.Wait()

		// Put the handoff between Close publishing the stop and broadcasting it.
		shortWriter.writeWake.Store(&closedWriteStop)
		releaseWriteEntry()
		synctest.Wait()
		close(stop.closed)
		select {
		case acquired := <-short:
			if acquired {
				t.Fatal("closed short writer kept the write permit")
			}
		default:
			t.Fatal("closed short writer did not return after the handoff")
		}
		select {
		case acquired := <-bulk:
			if !acquired {
				t.Fatal("open bulk writer could not acquire the write permit")
			}
		default:
			t.Fatal("closed short writer did not pass the permit to the bulk writer")
		}
	})
}
