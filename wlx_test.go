//go:build linux && (amd64 || arm64)

package wlx_test

import (
	"errors"
	"os"
	"strconv"
	"testing"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/sys"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
)

func restoreDefaultBackends(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		wlx.RegisterBackend(wlx.BackendWire, func(opts wlx.Options) (wlx.Transport, error) {
			return wire.Connect(opts)
		})
		wlx.RegisterFDBackend(wlx.BackendWire, func(fd int) (wlx.Transport, error) {
			dupFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				return nil, err
			}
			c, err := wire.ConnectFD(dupFD)
			if err != nil {
				return nil, err
			}
			_ = unix.Close(fd)
			return c, nil
		})
		wlx.RegisterBackend(wlx.BackendSys, func(opts wlx.Options) (wlx.Transport, error) {
			return sys.Connect(opts)
		})
		wlx.RegisterFDBackend(wlx.BackendSys, func(fd int) (wlx.Transport, error) {
			dupFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				return nil, err
			}
			c, err := sys.ConnectFD(dupFD)
			if err != nil {
				return nil, err
			}
			_ = unix.Close(fd)
			return c, nil
		})
	})
}

func countFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("cannot read /proc/self/fd: %v", err)
	}
	return len(entries)
}

// TestConnectAutoWaylandSocketFallbackPreservesInheritedFD verifies finding #37:
// when WAYLAND_SOCKET is set under BackendAuto and wire initialization fails,
// Connect falls back to sys on the exact same inherited socket FD and never
// silently switches to ambient WAYLAND_DISPLAY.
func TestConnectAutoWaylandSocketFallbackPreservesInheritedFD(t *testing.T) {
	restoreDefaultBackends(t)

	beforeFDs := countFDs(t)

	ambientCalled := false
	wireFailErr := errors.New("simulated wire fd init failure")
	wlx.RegisterBackend(wlx.BackendWire, func(opts wlx.Options) (wlx.Transport, error) {
		ambientCalled = true
		return nil, errors.New("ambient wire opener should not be called")
	})
	wlx.RegisterFDBackend(wlx.BackendWire, func(fd int) (wlx.Transport, error) {
		// Verify fd is still valid and open, then fail without closing it.
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
			t.Errorf("wire FDOpener received invalid fd %d: %v", fd, err)
		}
		return nil, wireFailErr
	})
	wlx.RegisterBackend(wlx.BackendSys, func(opts wlx.Options) (wlx.Transport, error) {
		ambientCalled = true
		return nil, errors.New("ambient sys opener should not be called")
	})
	wlx.RegisterFDBackend(wlx.BackendSys, func(fd int) (wlx.Transport, error) {
		dupFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		c, err := sys.ConnectFD(dupFD)
		if err != nil {
			return nil, err
		}
		_ = unix.Close(fd)
		return c, nil
	})

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	serverFD := fds[1]
	defer unix.Close(serverFD)

	t.Setenv("WAYLAND_SOCKET", strconv.Itoa(fds[0]))
	t.Setenv("WAYLAND_DISPLAY", "ambient-must-not-be-used")
	t.Setenv("WLX_BACKEND", "")

	conn, err := wlx.Connect(wlx.Options{Backend: wlx.BackendAuto})
	if err != nil {
		t.Fatalf("Connect(BackendAuto) fallback failed: %v", err)
	}
	if ambientCalled {
		_ = conn.Close()
		t.Fatalf("Connect fell back to ambient WAYLAND_DISPLAY opener")
	}
	if conn.BackendName() != "sys" {
		_ = conn.Close()
		t.Fatalf("expected fallback backend sys, got %q", conn.BackendName())
	}
	if got := os.Getenv("WAYLAND_SOCKET"); got != "" {
		_ = conn.Close()
		t.Fatalf("WAYLAND_SOCKET still set (%q) after Connect", got)
	}

	// Prove conn is actually attached to the inherited socketpair peer (serverFD).
	if _, err := conn.Display().Marshal(0, &wlx.CoreCallbackDesc, 1, []wlx.Arg{wlx.NewIDArg()}); err != nil {
		_ = conn.Close()
		t.Fatalf("Marshal(sync) on inherited socket: %v", err)
	}
	if err := conn.Flush(); err != nil {
		_ = conn.Close()
		t.Fatalf("Flush on inherited socket: %v", err)
	}
	var buf [64]byte
	n, err := unix.Read(serverFD, buf[:])
	if err != nil || n < 12 {
		_ = conn.Close()
		t.Fatalf("expected wl_display.sync bytes on inherited peer socket, got n=%d err=%v", n, err)
	}
	_ = conn.Close()
	_ = unix.Close(serverFD)

	if afterFDs := countFDs(t); afterFDs != beforeFDs {
		t.Fatalf("FD leak across BackendAuto WAYLAND_SOCKET fallback: before=%d after=%d", beforeFDs, afterFDs)
	}
}

// TestConnectAutoWaylandSocketAllFailNoAmbientFallback verifies that when all
// backends fail on an inherited WAYLAND_SOCKET (or WAYLAND_SOCKET is invalid),
// Connect closes the inherited FD and never falls back to WAYLAND_DISPLAY.
func TestConnectAutoWaylandSocketAllFailNoAmbientFallback(t *testing.T) {
	restoreDefaultBackends(t)

	beforeFDs := countFDs(t)
	ambientCalled := false
	wireErr := errors.New("wire fd error")
	sysErr := errors.New("sys fd error")

	wlx.RegisterBackend(wlx.BackendWire, func(opts wlx.Options) (wlx.Transport, error) {
		ambientCalled = true
		return nil, errors.New("ambient wire called")
	})
	wlx.RegisterFDBackend(wlx.BackendWire, func(fd int) (wlx.Transport, error) {
		return nil, wireErr
	})
	wlx.RegisterBackend(wlx.BackendSys, func(opts wlx.Options) (wlx.Transport, error) {
		ambientCalled = true
		return nil, errors.New("ambient sys called")
	})
	wlx.RegisterFDBackend(wlx.BackendSys, func(fd int) (wlx.Transport, error) {
		return nil, sysErr
	})

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	t.Setenv("WAYLAND_SOCKET", strconv.Itoa(fds[0]))
	t.Setenv("WAYLAND_DISPLAY", "ambient-must-not-be-used")
	t.Setenv("WLX_BACKEND", "")

	conn, err := wlx.Connect(wlx.Options{Backend: wlx.BackendAuto})
	if conn != nil {
		_ = conn.Close()
		t.Fatalf("expected error when both FD openers fail")
	}
	if !errors.Is(err, wireErr) || !errors.Is(err, sysErr) {
		t.Fatalf("expected joined wireErr and sysErr, got %v", err)
	}
	if ambientCalled {
		t.Fatalf("ambient WAYLAND_DISPLAY opener was called after WAYLAND_SOCKET failure")
	}
	// Inherited fd fds[0] must have been closed by Connect.
	if _, ferr := unix.FcntlInt(uintptr(fds[0]), unix.F_GETFD, 0); !errors.Is(ferr, unix.EBADF) {
		t.Fatalf("expected inherited fd %d to be closed on failure, F_GETFD err=%v", fds[0], ferr)
	}
	_ = unix.Close(fds[1])

	// Invalid WAYLAND_SOCKET must also fail without touching ambient openers.
	t.Setenv("WAYLAND_SOCKET", "not-a-number")
	if _, err := wlx.Connect(wlx.Options{Backend: wlx.BackendAuto}); err == nil {
		t.Fatalf("expected error for invalid WAYLAND_SOCKET")
	}
	if ambientCalled {
		t.Fatalf("ambient WAYLAND_DISPLAY opener was called for invalid WAYLAND_SOCKET")
	}

	if afterFDs := countFDs(t); afterFDs != beforeFDs {
		t.Fatalf("FD leak on failed WAYLAND_SOCKET Connect: before=%d after=%d", beforeFDs, afterFDs)
	}
}
