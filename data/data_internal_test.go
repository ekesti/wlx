//go:build linux

package data

import (
	"bytes"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWriteAllFDEnforcesOverallDeadlineAgainstTrickleReader(t *testing.T) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatalf("Pipe2: %v", err)
	}
	defer unix.Close(p[0])

	// Large payload (> Linux default 64 KiB pipe buffer) so writes hit EAGAIN.
	payload := bytes.Repeat([]byte("A"), 512<<10)

	// Trickle reader drains PIPE_BUF (4096 bytes) every 15ms (faster than stallTimeout=40ms),
	// making POLLOUT fire repeatedly; without an overall deadline, 512 KiB would take ~1.9s.
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 4096)
		tkr := time.NewTicker(15 * time.Millisecond)
		defer tkr.Stop()
		for {
			select {
			case <-stopReader:
				return
			case <-tkr.C:
				n, err := unix.Read(p[0], buf)
				if n <= 0 || err != nil {
					return
				}
			}
		}
	}()

	start := time.Now()
	writeAllFD(p[1], payload, 90*time.Millisecond, 40*time.Millisecond)
	elapsed := time.Since(start)
	_ = unix.Close(p[1])
	close(stopReader)
	<-readerDone

	if elapsed < 70*time.Millisecond || elapsed > 500*time.Millisecond {
		t.Fatalf("writeAllFD elapsed = %v, want bounded near 90ms overall deadline", elapsed)
	}
}
