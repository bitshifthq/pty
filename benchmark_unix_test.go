//go:build linux || (darwin && !ios) || dragonfly || freebsd || netbsd || openbsd || solaris

package pty_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/bitshifthq/pty"
	"golang.org/x/sys/unix"
)

func startBench(t testing.TB, exe string, args []string) *pty.Session {
	t.Helper()
	s, err := pty.Start(context.Background(), exe, args, pty.Options{Env: childEnv()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func BenchmarkPTY(b *testing.B) {
	b.Run("session", func(b *testing.B) {
		b.Run("ChildToHost", func(b *testing.B) { benchmarkBulk(b, "output", false) })
		b.Run("HostToChild", func(b *testing.B) { benchmarkBulk(b, "input", false) })
		b.Run("SlowReader", func(b *testing.B) { benchmarkBulk(b, "output", true) })
		b.Run("RoundTrip", benchmarkRoundTrip)
		b.Run("EchoDuringOutput", func(b *testing.B) {
			b.Run("Idle", func(b *testing.B) { benchmarkEchoDuringOutput(b, false) })
			b.Run("Loaded", func(b *testing.B) { benchmarkEchoDuringOutput(b, true) })
		})
		b.Run("StartAndClose", benchmarkLifecycle)
	})
}

func cpuTime(t testing.TB) time.Duration {
	t.Helper()
	var usage unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

func finishBenchmark(b *testing.B, s *pty.Session) *os.ProcessState {
	b.Helper()
	state, err := s.Wait()
	if err != nil {
		b.Fatal(err)
	}
	if err := s.Close(); err != nil {
		b.Fatal(err)
	}
	return state
}

func benchmarkBulk(b *testing.B, direction string, slow bool) {
	size := int64(b.N) * int64(len(testPayload))
	exe, argv := childCommand(b, direction, strconv.FormatInt(size, 10))
	s := startBench(b, exe, argv)
	defer func() { _ = s.Close() }()
	buf := make([]byte, len(testPayload))
	in := bufio.NewReader(s)
	readExact(b, in, buf[:7], []byte("ready\r\n"))
	b.SetBytes(int64(len(testPayload)))
	b.ReportAllocs()

	startCPU := cpuTime(b)
	b.ResetTimer()
	if direction == "output" {
		write(b, s, []byte("g"))
	}
	for i := range b.N {
		if direction == "output" {
			if slow && i%4 == 0 {
				time.Sleep(time.Millisecond)
			}
			readExact(b, in, buf, testPayload)
		} else {
			write(b, s, testPayload)
		}
	}
	readExact(b, in, buf[:4], []byte("done"))
	b.StopTimer()
	parentCPU := cpuTime(b) - startCPU
	write(b, s, []byte("q"))
	state := finishBenchmark(b, s)
	b.ReportMetric(float64(parentCPU.Nanoseconds())/float64(b.N), "parent-nsCPU/op")
	childCPU := state.UserTime() + state.SystemTime()
	b.ReportMetric(float64(childCPU.Nanoseconds())/float64(b.N), "child-whole-process-nsCPU/op")
}

func benchmarkRoundTrip(b *testing.B) {
	exe, argv := childCommand(b, "echo")
	s := startBench(b, exe, argv)
	defer func() { _ = s.Close() }()
	var sent, received [8]byte
	readExact(b, s, received[:7], []byte("ready\r\n"))
	latencies := make([]time.Duration, b.N)
	b.ReportAllocs()

	startCPU := cpuTime(b)
	b.ResetTimer()
	for i := range b.N {
		binary.LittleEndian.PutUint64(sent[:], uint64(i))
		start := time.Now()
		write(b, s, sent[:])
		readExact(b, s, received[:], sent[:])
		latencies[i] = time.Since(start)
	}
	b.StopTimer()
	parentCPU := cpuTime(b) - startCPU
	if err := s.Close(); err != nil {
		b.Fatal(err)
	}
	state, _ := s.Wait()
	b.ReportMetric(float64(parentCPU.Nanoseconds())/float64(b.N), "parent-nsCPU/op")
	b.ReportMetric(float64((state.UserTime()+state.SystemTime()).Nanoseconds())/float64(b.N), "child-whole-process-nsCPU/op")
	reportEchoLatency(b, latencies)
}

func benchmarkEchoDuringOutput(b *testing.B, loaded bool) {
	const maxSamples = 1_000_000
	if b.N > maxSamples {
		b.Fatalf("benchmark supports up to %d echo samples per run", maxSamples)
	}
	ctx, cancel := context.WithTimeout(b.Context(), time.Minute)
	defer cancel()
	s := startChild(b, ctx, pty.Options{}, "echo-during-output", strconv.Itoa(b.N), strconv.FormatBool(loaded))
	defer func() { _ = s.Close() }()
	in := bufio.NewReader(s)
	var token [8]byte
	var header [9]byte
	var bulk [echoBulkBlockSize]byte
	readExact(b, in, header[:7], []byte("ready\r\n"))
	if loaded {
		if frame, err := in.Peek(1); err != nil || frame[0] != 'B' {
			b.Fatalf("waiting for bulk output: %q, %v", frame, err)
		}
	}
	var bulkBlocks uint64
	latencies := make([]time.Duration, b.N)
	b.ReportAllocs()

	startCPU := cpuTime(b)
	b.ResetTimer()
	for i := range b.N {
		binary.LittleEndian.PutUint64(token[:], uint64(i))
		start := time.Now()
		write(b, s, token[:])
		for {
			if _, err := io.ReadFull(in, header[:]); err != nil {
				b.Fatal(err)
			}
			sequence := binary.LittleEndian.Uint64(header[1:])
			if header[0] == 'E' {
				if sequence != uint64(i) {
					b.Fatalf("echo output sequence %d, want %d", sequence, i)
				}
				latencies[i] = time.Since(start)
				break
			}
			if !loaded || header[0] != 'B' || sequence != bulkBlocks {
				b.Fatalf("bulk header = %q, sequence %d, want block %d", header[0], sequence, bulkBlocks)
			}
			readExact(b, in, bulk[:], testPayload[:len(bulk)])
			bulkBlocks++
		}
	}
	b.StopTimer()
	parentCPU := cpuTime(b) - startCPU
	write(b, s, []byte("q"))
	state := finishBenchmark(b, s)
	b.ReportMetric(float64(bulkBlocks)*echoBulkBlockSize/b.Elapsed().Seconds()/1e6, "bulk-MB/s")
	b.ReportMetric(float64(parentCPU.Nanoseconds())/float64(b.N), "parent-nsCPU/op")
	b.ReportMetric(float64((state.UserTime()+state.SystemTime()).Nanoseconds())/float64(b.N), "child-whole-process-nsCPU/op")
	reportEchoLatency(b, latencies)
}

func reportEchoLatency(b *testing.B, latencies []time.Duration) {
	slices.Sort(latencies)
	for _, p := range []int{50, 95, 99} {
		index := (len(latencies)*p+99)/100 - 1
		b.ReportMetric(float64(latencies[index].Nanoseconds()), "p"+strconv.Itoa(p)+"-ns")
	}
}

func benchmarkLifecycle(b *testing.B) {
	exe, argv := childCommand(b, "idle")
	var ready [7]byte
	var startTotal, closeTotal time.Duration
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		s := startBench(b, exe, argv)
		readExact(b, s, ready[:], []byte("ready\r\n"))
		closeStart := time.Now()
		startTotal += closeStart.Sub(start)
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
		closeTotal += time.Since(closeStart)
	}
	b.StopTimer()
	b.ReportMetric(float64(startTotal.Nanoseconds())/float64(b.N), "ready-ns/op")
	b.ReportMetric(float64(closeTotal.Nanoseconds())/float64(b.N), "close-ns/op")
}
