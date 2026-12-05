//go:build linux

package loop_test

import (
	"encoding/binary"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ekesti/wlx/loop"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/wire"
	"golang.org/x/sys/unix"
)

func TestLoopPostSignalTimerAndWaylandEvent(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])

	conn, err := wire.ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	var signals, posts, ticks, cbDone atomic.Int32
	l, err := loop.New(conn, func() { signals.Add(1) })
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}
	defer l.Close()

	tm, err := l.AddTimer(func() { ticks.Add(1) })
	if err != nil {
		t.Fatalf("AddTimer: %v", err)
	}

	// Register a wl_callback and write its done event from the server socket.
	cb, err := core.DisplayFromObject(conn.Display()).Sync()
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	cb.SetListener(core.CallbackListener{
		Done: func(uint32) { cbDone.Add(1) },
	})
	var ev []byte
	ev = binary.LittleEndian.AppendUint32(ev, cb.ID())
	ev = binary.LittleEndian.AppendUint32(ev, 12<<16) // done opcode 0
	ev = binary.LittleEndian.AppendUint32(ev, 42)
	if _, err := unix.Write(fds[1], ev); err != nil {
		t.Fatalf("write server event: %v", err)
	}

	l.Signal()
	l.Post(func() { posts.Add(1) })
	tm.ArmOnce(5 * time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for (signals.Load() == 0 || posts.Load() == 0 || ticks.Load() == 0 || cbDone.Load() == 0) && time.Now().Before(deadline) {
		if err := l.Step(); err != nil {
			t.Fatalf("Step: %v", err)
		}
	}
	if signals.Load() == 0 || posts.Load() != 1 || ticks.Load() == 0 || cbDone.Load() != 1 {
		t.Fatalf("got signals=%d posts=%d ticks=%d cbDone=%d", signals.Load(), posts.Load(), ticks.Load(), cbDone.Load())
	}

	// Verify Run + Quit from another goroutine.
	done := make(chan error, 1)
	go func() { done <- l.Run() }()
	time.Sleep(5 * time.Millisecond)
	l.Quit()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not exit after Quit")
	}
}
