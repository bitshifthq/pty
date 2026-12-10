//go:build !android

package pty

import (
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func BenchmarkReadyPollableRead(b *testing.B) {

	for _, tc := range []struct {
		name    string
		workers int
	}{
		{"single", 1},
		{"parallel", linuxWaitLimit},
	} {
		b.Run(tc.name, func(b *testing.B) {
			const burst = 128
			type fixture struct {
				session *Session
				slave   int
			}
			fixtures := make([]fixture, tc.workers)
			for i := range fixtures {
				master, slave, err := openPair()
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = unix.Close(slave) })
				file, err := openPollableMaster(master)
				if err != nil {
					b.Fatal(err)
				}
				s := &Session{term: terminal{master: file}}
				s.term.masterStarted()
				b.Cleanup(func() { _ = s.term.close() })
				fixtures[i] = fixture{s, slave}
			}
			var src [burst]byte
			for i := range src {
				src[i] = byte(i%26) + 'a'
			}
			loop := func(f fixture, reads int) {
				var dst [1]byte
				i := burst
				for range reads {
					if i == burst {
						if n, err := unix.Write(f.slave, src[:]); n != burst || err != nil {
							b.Errorf("fill = %d, %v", n, err)
							return
						}
						i = 0
					}
					if n, err := f.session.Read(dst[:]); n != 1 || err != nil || dst[0] != src[i] {
						b.Errorf("read = %d, %v, %q at %d", n, err, dst[0], i)
						return
					}
					i++
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			if tc.workers == 1 {
				loop(fixtures[0], b.N)
			} else {
				var workers sync.WaitGroup
				for i, fixture := range fixtures {
					reads := b.N / tc.workers
					if i < b.N%tc.workers {
						reads++
					}
					workers.Go(func() { loop(fixture, reads) })
				}
				workers.Wait()
			}
		})
	}
}
