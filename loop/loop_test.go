//go:build linux

package loop_test

import (
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/loop"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/wire"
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

func TestLoopClosedRunDoesNotSpinAndBackpressureStaysResponsive(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])
	_ = unix.SetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_SNDBUF, 4096)
	_ = unix.SetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_RCVBUF, 4096)

	conn, err := wire.ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	l, err := loop.New(conn, nil)
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}

	// Fill socket send buffer until TryFlush hits EAGAIN.
	disp := core.DisplayFromObject(conn.Display())
	hitBackpressure := false
	for range 4000 {
		if _, err := disp.Sync(); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if err := conn.TryFlush(); errors.Is(err, unix.EAGAIN) {
			hitBackpressure = true
			break
		}
	}
	if !hitBackpressure {
		t.Log("could not saturate socket send buffer on this kernel; continuing")
	}

	// Even with a full Wayland socket, a posted task + Quit must wake and return promptly.
	var ran atomic.Bool
	done := make(chan error, 1)
	go func() { done <- l.Run() }()
	l.Post(func() {
		ran.Store(true)
		l.Quit()
	})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run under backpressure: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Loop.Run stalled under Wayland socket backpressure")
	}
	if !ran.Load() {
		t.Fatal("posted task did not run under backpressure")
	}

	// Calling Run after Close (without Quit) must fail immediately with wlx.ErrDestroyed instead of spinning.
	l.Close()
	l2, err := loop.New(conn, nil)
	if err != nil {
		t.Fatalf("loop.New 2: %v", err)
	}
	l2.Close()
	if err := l2.Run(); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("Run after Close = %v, want ErrDestroyed", err)
	}
}

func TestLoopStaleTimerSuppressedWhenDisarmedOrRearmedInSameStep(t *testing.T) {
	for _, rearm := range []bool{false, true} {
		name := "disarm"
		if rearm {
			name = "rearm"
		}
		t.Run(name, func(t *testing.T) {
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

			l, err := loop.New(conn, nil)
			if err != nil {
				t.Fatalf("loop.New: %v", err)
			}
			defer l.Close()

			var ticks, cbRan atomic.Int32
			tm, err := l.AddTimer(func() { ticks.Add(1) })
			if err != nil {
				t.Fatalf("AddTimer: %v", err)
			}

			// Register wl_callback.done that disarms (or disarms + rearms) tm during DispatchPending,
			// matching the key-A-release + key-B-press race in audit #53.
			cb, err := core.DisplayFromObject(conn.Display()).Sync()
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			cb.SetListener(core.CallbackListener{
				Done: func(uint32) {
					cbRan.Add(1)
					tm.Disarm()
					if rearm {
						tm.ArmOnce(500 * time.Millisecond)
					}
				},
			})
			_ = conn.Flush()

			// Expire timer BEFORE Step so both timerfd and Wayland socket are ready in the same epoll batch.
			tm.ArmOnce(2 * time.Millisecond)
			time.Sleep(15 * time.Millisecond)

			var ev []byte
			ev = binary.LittleEndian.AppendUint32(ev, cb.ID())
			ev = binary.LittleEndian.AppendUint32(ev, 12<<16)
			ev = binary.LittleEndian.AppendUint32(ev, 1)
			if _, err := unix.Write(fds[1], ev); err != nil {
				t.Fatalf("write server event: %v", err)
			}

			if err := l.Step(); err != nil {
				t.Fatalf("Step: %v", err)
			}
			if cbRan.Load() != 1 {
				t.Fatalf("Wayland callback did not run in Step: cbRan=%d", cbRan.Load())
			}
			if ticks.Load() != 0 {
				t.Fatalf("stale timer fired %d times despite %s in same Step batch", ticks.Load(), name)
			}
		})
	}
}

func TestLoopConcurrentTimerOpsAndCloseNoRace(t *testing.T) {
	for range 20 {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Socketpair: %v", err)
		}
		conn, err := wire.ConnectFD(fds[0])
		if err != nil {
			_ = unix.Close(fds[1])
			t.Fatalf("ConnectFD: %v", err)
		}
		l, err := loop.New(conn, nil)
		if err != nil {
			_ = conn.Close()
			_ = unix.Close(fds[1])
			t.Fatalf("loop.New: %v", err)
		}

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for range 10 {
				tm, err := l.AddTimer(func() {})
				if err == nil {
					tm.ArmOnce(time.Millisecond)
					tm.Disarm()
					l.RemoveTimer(tm)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 10 {
				tm, err := l.AddTimer(func() {})
				if err == nil {
					tm.ArmOnce(time.Millisecond)
				}
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(time.Millisecond)
			l.Close()
		}()
		wg.Wait()
		l.Close()
		_ = conn.Close()
		_ = unix.Close(fds[1])
	}
}
