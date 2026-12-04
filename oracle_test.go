//go:build linux && (amd64 || arm64)

package wlx_test

import (
	"bytes"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"github.com/ekesti/wlx/proto/xdg"
	_ "github.com/ekesti/wlx/sys"
	_ "github.com/ekesti/wlx/wire"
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
