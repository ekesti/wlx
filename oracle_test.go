//go:build linux && (amd64 || arm64)

package wlx_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"github.com/ekesti/wlx/proto/xdg"
	"github.com/ekesti/wlx/sys"
	"github.com/ekesti/wlx/wire"
	"golang.org/x/sys/unix"
)

type globalKey struct {
	iface   string
	version uint32
}

type dmabufSnapshot struct {
	mainDevice  []byte
	tableBytes  []byte
	tranches    int
	trancheFmts [][]byte
	done        bool
}

type probeResult struct {
	globals    map[uint32]globalKey
	shmFormats map[uint32]bool
	dmabuf     dmabufSnapshot
	hasNative  bool
	rawDisplay uintptr
	rawSurface uintptr
}

func runLiveProbe(t *testing.T, backend wlx.Backend) probeResult {
	t.Helper()

	conn, err := wlx.Connect(wlx.Options{Backend: backend})
	if err != nil {
		t.Fatalf("Connect(%v): %v", backend, err)
	}
	defer conn.Close()

	res := probeResult{
		globals:    make(map[uint32]globalKey),
		shmFormats: make(map[uint32]bool),
	}

	if nh, ok := conn.(wlx.NativeHandles); ok {
		res.hasNative = true
		res.rawDisplay = nh.RawDisplay()
	}

	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		t.Fatalf("[%s] GetRegistry: %v", conn.BackendName(), err)
	}

	var compName, shmName, wmName, dmabufName uint32
	reg.SetListener(core.RegistryListener{
		Global: func(name uint32, iface string, version uint32) {
			res.globals[name] = globalKey{iface: iface, version: version}
			switch iface {
			case core.CompositorInterface.Name:
				compName = name
			case core.ShmInterface.Name:
				shmName = name
			case xdg.WmBaseInterface.Name:
				wmName = name
			case wp.LinuxDmabufV1Interface.Name:
				dmabufName = name
			}
		},
	})

	if err := conn.Roundtrip(); err != nil {
		t.Fatalf("[%s] registry Roundtrip: %v", conn.BackendName(), err)
	}

	// Bind wl_shm and collect supported pixel formats.
	if shmName != 0 {
		shmObj, err := reg.Bind(shmName, &core.ShmInterface, 1)
		if err != nil {
			t.Fatalf("[%s] Bind wl_shm: %v", conn.BackendName(), err)
		}
		shm := core.ShmFromObject(shmObj)
		shm.SetListener(core.ShmListener{
			Format: func(format uint32) {
				res.shmFormats[format] = true
			},
		})
	}

	// Bind wl_compositor + xdg_wm_base and create/destroy an xdg_toplevel surface.
	if compName != 0 && wmName != 0 {
		compVer := min(res.globals[compName].version, core.CompositorInterface.Version)
		compObj, err := reg.Bind(compName, &core.CompositorInterface, compVer)
		if err != nil {
			t.Fatalf("[%s] Bind wl_compositor: %v", conn.BackendName(), err)
		}
		wmVer := min(res.globals[wmName].version, xdg.WmBaseInterface.Version)
		wmObj, err := reg.Bind(wmName, &xdg.WmBaseInterface, wmVer)
		if err != nil {
			t.Fatalf("[%s] Bind xdg_wm_base: %v", conn.BackendName(), err)
		}
		comp := core.CompositorFromObject(compObj)
		wm := xdg.WmBaseFromObject(wmObj)
		wm.SetListener(xdg.WmBaseListener{
			Ping: func(serial uint32) {
				_ = wm.Pong(serial)
			},
		})

		surf, err := comp.CreateSurface()
		if err != nil {
			t.Fatalf("[%s] CreateSurface: %v", conn.BackendName(), err)
		}
		if nh, ok := conn.(wlx.NativeHandles); ok {
			res.rawSurface = nh.RawSurface(surf.Object)
		}

		xdgSurf, err := wm.GetXdgSurface(surf)
		if err != nil {
			t.Fatalf("[%s] GetXdgSurface: %v", conn.BackendName(), err)
		}
		top, err := xdgSurf.GetToplevel()
		if err != nil {
			t.Fatalf("[%s] GetToplevel: %v", conn.BackendName(), err)
		}
		if err := top.SetTitle("wlx-oracle"); err != nil {
			t.Fatalf("[%s] SetTitle: %v", conn.BackendName(), err)
		}
		if err := top.SetAppId("dev.ekesti.wlx.oracle"); err != nil {
			t.Fatalf("[%s] SetAppId: %v", conn.BackendName(), err)
		}
		if err := surf.Commit(); err != nil {
			t.Fatalf("[%s] Commit: %v", conn.BackendName(), err)
		}

		defer func() {
			_ = top.Destroy()
			_ = xdgSurf.Destroy()
			_ = surf.Destroy()
			_ = wm.Destroy()
		}()
	}

	// Bind zwp_linux_dmabuf_v1 (v4) and capture full feedback snapshot.
	if dmabufName != 0 && res.globals[dmabufName].version >= 4 {
		dmObj, err := reg.Bind(dmabufName, &wp.LinuxDmabufV1Interface, 4)
		if err != nil {
			t.Fatalf("[%s] Bind dmabuf: %v", conn.BackendName(), err)
		}
		dm := wp.LinuxDmabufV1FromObject(dmObj)
		fb, err := dm.GetDefaultFeedback()
		if err != nil {
			t.Fatalf("[%s] GetDefaultFeedback: %v", conn.BackendName(), err)
		}
		fb.SetListener(wp.LinuxDmabufFeedbackV1Listener{
			MainDevice: func(device []byte) {
				res.dmabuf.mainDevice = append([]byte(nil), device...)
			},
			FormatTable: func(fd int, size uint32) {
				defer unix.Close(fd)
				mem, merr := unix.Mmap(fd, 0, int(size), unix.PROT_READ, unix.MAP_PRIVATE)
				if merr != nil {
					t.Errorf("[%s] mmap format_table: %v", conn.BackendName(), merr)
					return
				}
				res.dmabuf.tableBytes = append([]byte(nil), mem...)
				_ = unix.Munmap(mem)
			},
			TrancheFormats: func(indices []byte) {
				res.dmabuf.trancheFmts = append(res.dmabuf.trancheFmts, append([]byte(nil), indices...))
			},
			TrancheDone: func() {
				res.dmabuf.tranches++
			},
			Done: func() {
				res.dmabuf.done = true
			},
		})
		defer func() {
			_ = fb.Destroy()
			_ = dm.Destroy()
		}()
	}

	if err := conn.Roundtrip(); err != nil {
		t.Fatalf("[%s] final Roundtrip: %v", conn.BackendName(), err)
	}
	return res
}

func TestDifferentialWireVsSys(t *testing.T) {
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == "" {
		t.Skip("no live Wayland display available")
	}

	w := runLiveProbe(t, wlx.BackendWire)
	s := runLiveProbe(t, wlx.BackendSys)

	if w.hasNative {
		t.Fatalf("wire backend should not implement NativeHandles")
	}
	if !s.hasNative || s.rawDisplay == 0 || s.rawSurface == 0 {
		t.Fatalf("sys backend missing native handles: has=%v dpy=%#x surf=%#x", s.hasNative, s.rawDisplay, s.rawSurface)
	}

	if !reflect.DeepEqual(w.globals, s.globals) {
		t.Fatalf("globals mismatch between wire (%d) and sys (%d)", len(w.globals), len(s.globals))
	}
	if !reflect.DeepEqual(w.shmFormats, s.shmFormats) {
		t.Fatalf("shm formats mismatch: wire=%v sys=%v", w.shmFormats, s.shmFormats)
	}
	if w.dmabuf.done != s.dmabuf.done || w.dmabuf.tranches != s.dmabuf.tranches {
		t.Fatalf("dmabuf feedback metadata mismatch: wire=(done=%v tranches=%d) sys=(done=%v tranches=%d)",
			w.dmabuf.done, w.dmabuf.tranches, s.dmabuf.done, s.dmabuf.tranches)
	}
	if !bytes.Equal(w.dmabuf.mainDevice, s.dmabuf.mainDevice) {
		t.Fatalf("dmabuf main_device mismatch: wire=%x sys=%x", w.dmabuf.mainDevice, s.dmabuf.mainDevice)
	}
	if !bytes.Equal(w.dmabuf.tableBytes, s.dmabuf.tableBytes) {
		t.Fatalf("dmabuf format_table bytes mismatch: wire=%dB sys=%dB", len(w.dmabuf.tableBytes), len(s.dmabuf.tableBytes))
	}
	if !reflect.DeepEqual(w.dmabuf.trancheFmts, s.dmabuf.trancheFmts) {
		t.Fatalf("dmabuf tranche_formats mismatch")
	}

	t.Logf("wire == sys differential oracle PASSED: %d globals, %d shm formats, %dB dmabuf table (%d tranches), sys RawDisplay=%#x RawSurface=%#x",
		len(w.globals), len(w.shmFormats), len(w.dmabuf.tableBytes), w.dmabuf.tranches, s.rawDisplay, s.rawSurface)
}

func TestDestroyedObjectSafetyBothBackends(t *testing.T) {
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == "" {
		t.Skip("no live Wayland display available")
	}

	for _, b := range []wlx.Backend{wlx.BackendWire, wlx.BackendSys} {
		conn, err := wlx.Connect(wlx.Options{Backend: b})
		if err != nil {
			t.Fatalf("Connect(%v): %v", b, err)
		}

		disp := core.DisplayFromObject(conn.Display())
		reg, err := disp.GetRegistry()
		if err != nil {
			_ = conn.Close()
			t.Fatalf("[%s] GetRegistry: %v", conn.BackendName(), err)
		}
		var compName uint32
		reg.SetListener(core.RegistryListener{
			Global: func(name uint32, iface string, _ uint32) {
				if iface == core.CompositorInterface.Name {
					compName = name
				}
			},
		})
		if err := conn.Roundtrip(); err != nil {
			_ = conn.Close()
			t.Fatalf("[%s] Roundtrip: %v", conn.BackendName(), err)
		}

		compObj, err := reg.Bind(compName, &core.CompositorInterface, 4)
		if err != nil {
			_ = conn.Close()
			t.Fatalf("[%s] Bind compositor: %v", conn.BackendName(), err)
		}
		surf, err := core.CompositorFromObject(compObj).CreateSurface()
		if err != nil {
			_ = conn.Close()
			t.Fatalf("[%s] CreateSurface: %v", conn.BackendName(), err)
		}

		// Calling DestroyProxy inside wl_callback.done must be idempotent (no double-free on sys).
		cb, err := disp.Sync()
		if err != nil {
			_ = conn.Close()
			t.Fatalf("[%s] Sync: %v", conn.BackendName(), err)
		}
		cbFired := false
		cb.SetListener(core.CallbackListener{
			Done: func(uint32) {
				cbFired = true
				cb.DestroyProxy()
			},
		})
		if err := conn.Roundtrip(); err != nil || !cbFired {
			_ = conn.Close()
			t.Fatalf("[%s] callback sync failed: fired=%v err=%v", conn.BackendName(), cbFired, err)
		}

		// Destroy surface once, then reuse the value copy: must return ErrDestroyed without crashing.
		if err := surf.Destroy(); err != nil {
			_ = conn.Close()
			t.Fatalf("[%s] first Destroy: %v", conn.BackendName(), err)
		}
		if err := surf.Commit(); !errors.Is(err, wlx.ErrDestroyed) {
			_ = conn.Close()
			t.Fatalf("[%s] Commit after Destroy = %v, want ErrDestroyed", conn.BackendName(), err)
		}
		if err := surf.Destroy(); !errors.Is(err, wlx.ErrDestroyed) {
			_ = conn.Close()
			t.Fatalf("[%s] second Destroy = %v, want ErrDestroyed", conn.BackendName(), err)
		}
		surf.DestroyProxy() // must be a safe no-op

		// Passing a destroyed object as an argument must return ErrDestroyed (no C UAF on sys).
		surf2, err := core.CompositorFromObject(compObj).CreateSurface()
		if err != nil {
			_ = conn.Close()
			t.Fatalf("[%s] CreateSurface 2: %v", conn.BackendName(), err)
		}
		if err := surf2.Attach(core.Buffer{Object: surf.Object}, 0, 0); !errors.Is(err, wlx.ErrDestroyed) {
			_ = conn.Close()
			t.Fatalf("[%s] Attach(destroyed) = %v, want ErrDestroyed", conn.BackendName(), err)
		}
		_ = surf2.Destroy()

		// Passing nil InterfaceDesc to Registry.Bind must return an error instead of panicking.
		if _, err := reg.Bind(compName, nil, 1); err == nil {
			_ = conn.Close()
			t.Fatalf("[%s] Bind(nil iface) expected error, got nil", conn.BackendName())
		}

		// Embedded NUL in string argument must be rejected identically on both backends.
		if _, err := reg.Bind(compName, &wlx.InterfaceDesc{Name: "bad\x00name"}, 1); err == nil {
			_ = conn.Close()
			t.Fatalf("[%s] embedded NUL string expected error, got nil", conn.BackendName())
		}

		// Cross-connection Object must be rejected.
		conn2, err := wlx.Connect(wlx.Options{Backend: b})
		if err != nil {
			_ = conn.Close()
			t.Fatalf("Connect2(%v): %v", b, err)
		}
		foreignDisp := conn2.Display()
		if _, err := conn.Marshal(foreignDisp, 0, &core.CallbackInterface, 1, []wlx.Arg{wlx.NewIDArg()}); !errors.Is(err, wlx.ErrDestroyed) {
			_ = conn2.Close()
			_ = conn.Close()
			t.Fatalf("[%s] Marshal(foreign conn obj) = %v, want ErrDestroyed", conn.BackendName(), err)
		}
		_ = conn2.Close()

		_ = conn.Close()
	}
}

func makePairConn(t *testing.T, backend wlx.Backend) (wlx.Transport, int) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0) // intentionally without CLOEXEC to verify ConnectFD sets it
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	var conn wlx.Transport
	if backend == wlx.BackendWire {
		conn, err = wire.ConnectFD(fds[0])
	} else {
		conn, err = sys.ConnectFD(fds[0])
	}
	if err != nil {
		_ = unix.Close(fds[1])
		t.Fatalf("ConnectFD(%v): %v", backend, err)
	}
	return conn, fds[1]
}

// TestCloseInsideCallbackAndSafetyBothBackends verifies:
//  1. Calling Close() inside an event callback never frees libwayland display mid-dispatch (sys)
//     and stops further callbacks in the same batch on both backends.
//  2. Requests newer than the bound interface version are rejected locally with ErrUnsupported.
//  3. Messages > 4096 bytes are rejected locally on both backends.
//  4. ConnectFD sets FD_CLOEXEC and WAYLAND_SOCKET is unset in Go env on both backends.
func TestCloseInsideCallbackAndSafetyBothBackends(t *testing.T) {
	for _, b := range []wlx.Backend{wlx.BackendWire, wlx.BackendSys} {
		// 1. Close inside callback + FD_CLOEXEC verification.
		conn, srvFD := makePairConn(t, b)
		flags, err := unix.FcntlInt(uintptr(conn.DisplayFD()), unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC == 0 {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] ConnectFD did not set FD_CLOEXEC (flags=%#x err=%v)", conn.BackendName(), flags, err)
		}

		disp := core.DisplayFromObject(conn.Display())
		cb1, err := disp.Sync()
		if err != nil {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] Sync 1: %v", conn.BackendName(), err)
		}
		cb2, err := disp.Sync()
		if err != nil {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] Sync 2: %v", conn.BackendName(), err)
		}
		if err := conn.Flush(); err != nil {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] Flush: %v", conn.BackendName(), err)
		}

		cb2Fired := false
		cb1.SetListener(core.CallbackListener{
			Done: func(uint32) { _ = conn.Close() },
		})
		cb2.SetListener(core.CallbackListener{
			Done: func(uint32) { cb2Fired = true },
		})

		var batch []byte
		for _, id := range []uint32{cb1.ID(), cb2.ID()} {
			batch = binary.LittleEndian.AppendUint32(batch, id)
			batch = binary.LittleEndian.AppendUint32(batch, (12<<16)|0)
			batch = binary.LittleEndian.AppendUint32(batch, 1)
		}
		if _, err := unix.Write(srvFD, batch); err != nil {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] write: %v", conn.BackendName(), err)
		}
		ready, err := conn.PrepareRead()
		if err != nil {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] PrepareRead: %v", conn.BackendName(), err)
		}
		if ready {
			if err := conn.ReadEvents(); err != nil {
				_ = conn.Close()
				_ = unix.Close(srvFD)
				t.Fatalf("[%s] ReadEvents: %v", conn.BackendName(), err)
			}
		}
		if err := conn.DispatchPending(); !errors.Is(err, wlx.ErrDisconnected) {
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] DispatchPending after Close in callback = %v, want ErrDisconnected", conn.BackendName(), err)
		}
		if cb2Fired {
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] second callback fired after Close()", conn.BackendName())
		}
		_ = unix.Close(srvFD)

		// 2. Version since check, child-version inheritance (frame on v6 surface), & >4096B size check.
		conn2, srvFD2 := makePairConn(t, b)
		disp2 := core.DisplayFromObject(conn2.Display())
		reg2, _ := disp2.GetRegistry()
		compObj, err := reg2.Bind(1, &core.CompositorInterface, 4)
		if err != nil {
			_ = conn2.Close()
			_ = unix.Close(srvFD2)
			t.Fatalf("[%s] Bind compositor v4: %v", conn2.BackendName(), err)
		}
		surf, err := core.CompositorFromObject(compObj).CreateSurface()
		if err != nil {
			_ = conn2.Close()
			_ = unix.Close(srvFD2)
			t.Fatalf("[%s] CreateSurface: %v", conn2.BackendName(), err)
		}
		// Typed child constructor inheriting parent v4 on a v1 child (wl_callback) MUST succeed!
		if cb, err := surf.Frame(); err != nil {
			_ = conn2.Close()
			_ = unix.Close(srvFD2)
			t.Fatalf("[%s] Surface.Frame on v4 surface failed: %v", conn2.BackendName(), err)
		} else {
			cb.DestroyProxy()
		}
		// wl_surface.offset requires v5.
		if err := surf.Offset(1, 2); !errors.Is(err, wlx.ErrUnsupported) {
			_ = conn2.Close()
			_ = unix.Close(srvFD2)
			t.Fatalf("[%s] Surface.Offset on v4 = %v, want ErrUnsupported", conn2.BackendName(), err)
		}
		// >4096B title must be rejected locally on both backends.
		wmObj, _ := reg2.Bind(2, &xdg.WmBaseInterface, 1)
		xs, _ := xdg.WmBaseFromObject(wmObj).GetXdgSurface(surf)
		top, _ := xs.GetToplevel()
		if err := top.SetTitle(strings.Repeat("x", 4100)); err == nil {
			_ = conn2.Close()
			_ = unix.Close(srvFD2)
			t.Fatalf("[%s] SetTitle(4100B) expected error, got nil", conn2.BackendName())
		}
		_ = conn2.Close()
		_ = unix.Close(srvFD2)

		// 3. WAYLAND_SOCKET must be unset in Go env after Connect.
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Socketpair: %v", err)
		}
		t.Setenv("WAYLAND_SOCKET", strconv.Itoa(fds[0]))
		c3, err := wlx.Connect(wlx.Options{Backend: b})
		if err != nil {
			_ = unix.Close(fds[0])
			_ = unix.Close(fds[1])
			t.Fatalf("Connect(WAYLAND_SOCKET, %v): %v", b, err)
		}
		if got := os.Getenv("WAYLAND_SOCKET"); got != "" {
			_ = c3.Close()
			_ = unix.Close(fds[1])
			t.Fatalf("[%s] WAYLAND_SOCKET still set (%q) after Connect", c3.BackendName(), got)
		}
		_ = c3.Close()
		_ = unix.Close(fds[1])
	}
}

// TestSysHardeningFixes tests backend parity & sys-specific fixes:
// - Flush under an active PrepareRead returns EAGAIN on backpressure on BOTH wire and sys.
// - MaxVersion returns non-zero supported version bounds on BOTH wire and sys.
// - Marshal after peer disconnect surfaces an error instead of returning nil.
// - Concurrent Marshal and DestroyProxy never crash or race.
func TestSysHardeningFixes(t *testing.T) {
	// 1. Flush under active PrepareRead must return EAGAIN (no deadlock / no epoll stall) on BOTH wire and sys.
	for _, b := range []wlx.Backend{wlx.BackendWire, wlx.BackendSys} {
		conn, srvFD := makePairConn(t, b)
		if mv := conn.MaxVersion(&core.CompositorInterface); mv == 0 || mv > core.CompositorInterface.Version {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] MaxVersion(wl_compositor) = %d, want 1..%d", conn.BackendName(), mv, core.CompositorInterface.Version)
		}
		if mv := conn.MaxVersion(&xdg.OutputManagerV1Interface); mv != xdg.OutputManagerV1Interface.Version {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] MaxVersion(zxdg_output_manager_v1) = %d, want %d", conn.BackendName(), mv, xdg.OutputManagerV1Interface.Version)
		}

		_ = unix.SetsockoptInt(conn.DisplayFD(), unix.SOL_SOCKET, unix.SO_SNDBUF, 4096)
		_ = unix.SetsockoptInt(srvFD, unix.SOL_SOCKET, unix.SO_RCVBUF, 4096)

		disp := core.DisplayFromObject(conn.Display())
		reg, _ := disp.GetRegistry()
		compObj, _ := reg.Bind(1, &core.CompositorInterface, 4)
		surf, _ := core.CompositorFromObject(compObj).CreateSurface()

		// Make socket readable so a nested PrepareRead+ReadEvents inside Flush would have stalled.
		var ev []byte
		ev = binary.LittleEndian.AppendUint32(ev, reg.ID())
		ev = binary.LittleEndian.AppendUint32(ev, (12<<16)|1) // global_remove
		ev = binary.LittleEndian.AppendUint32(ev, 99)
		_, _ = unix.Write(srvFD, ev)

		ready, err := conn.PrepareRead()
		if err != nil || !ready {
			_ = conn.Close()
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] PrepareRead: ready=%v err=%v", conn.BackendName(), ready, err)
		}
		// Fill send buffer until Flush hits EAGAIN.
		flushDone := make(chan error, 1)
		go func() {
			for i := 0; i < 4000; i++ {
				_ = surf.DamageBuffer(0, 0, 100, 100)
				if ferr := conn.Flush(); ferr != nil {
					flushDone <- ferr
					return
				}
			}
			flushDone <- nil
		}()
		select {
		case ferr := <-flushDone:
			if !errors.Is(ferr, unix.EAGAIN) {
				t.Fatalf("[%s] Flush under PrepareRead = %v, want EAGAIN", conn.BackendName(), ferr)
			}
		case <-time.After(2 * time.Second):
			_ = unix.Close(srvFD)
			t.Fatalf("[%s] Flush deadlocked/blocked while PrepareRead was active", conn.BackendName())
		}
		conn.CancelRead()
		_ = conn.Close()
		_ = unix.Close(srvFD)
	}

	// 2. Post-disconnect Marshal must return an error once libwayland records display error, not nil.
	conn2, srvFD2 := makePairConn(t, wlx.BackendSys)
	disp2 := core.DisplayFromObject(conn2.Display())
	reg2, _ := disp2.GetRegistry()
	compObj2, _ := reg2.Bind(1, &core.CompositorInterface, 4)
	surf2, _ := core.CompositorFromObject(compObj2).CreateSurface()
	_ = unix.Close(srvFD2)
	if ready, _ := conn2.PrepareRead(); ready {
		_ = conn2.ReadEvents() // observes peer EOF and sets libwayland display->last_error
	}
	if err := surf2.Commit(); err == nil {
		_ = conn2.Close()
		t.Fatalf("sys Marshal(Commit) after disconnect returned nil, want error")
	}
	_ = conn2.Close()

	// 3. Concurrent Marshal and DestroyProxy must be race-free and crash-free.
	conn3, srvFD3 := makePairConn(t, wlx.BackendSys)
	defer func() {
		_ = conn3.Close()
		_ = unix.Close(srvFD3)
	}()
	go func() {
		buf := make([]byte, 8192)
		for {
			if n, err := unix.Read(srvFD3, buf); n <= 0 || err != nil {
				return
			}
		}
	}()
	disp3 := core.DisplayFromObject(conn3.Display())
	reg3, _ := disp3.GetRegistry()
	compObj3, _ := reg3.Bind(1, &core.CompositorInterface, 4)
	comp3 := core.CompositorFromObject(compObj3)
	for iter := 0; iter < 50; iter++ {
		s, err := comp3.CreateSurface()
		if err != nil {
			t.Fatalf("CreateSurface: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = s.DamageBuffer(0, 0, 10, 10)
			}
		}()
		go func() {
			defer wg.Done()
			_ = s.Destroy()
		}()
		wg.Wait()
	}
}
