//go:build linux && (amd64 || arm64)

package dmabuf_test

import (
	"encoding/binary"
	"os"
	"strings"
	"testing"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/dmabuf"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"github.com/ekesti/wlx/wire"
	"golang.org/x/sys/unix"
)

func TestDRMSyncobjKernelIoctls(t *testing.T) {
	renderPath, err := dmabuf.FindRenderNode(0)
	if err != nil {
		t.Skipf("no DRM render node available: %v", err)
	}

	node, err := dmabuf.OpenRenderNode(renderPath)
	if err != nil {
		t.Skipf("cannot open %s: %v", renderPath, err)
	}
	defer node.Close()

	// 1. Create timeline + scratch syncobjs.
	tl, err := node.CreateSyncobj(false)
	if err != nil {
		t.Fatalf("CreateSyncobj(tl): %v", err)
	}
	defer node.DestroySyncobj(tl)

	scratch, err := node.CreateSyncobj(false)
	if err != nil {
		t.Fatalf("CreateSyncobj(scratch): %v", err)
	}
	defer node.DestroySyncobj(scratch)

	// 2. Export syncobj FD and re-import as a second handle.
	rawFD, err := node.ExportSyncobjFD(tl)
	if err != nil {
		t.Fatalf("ExportSyncobjFD: %v", err)
	}
	defer unix.Close(rawFD)

	tlAlias, err := node.ImportSyncobjFD(rawFD)
	if err != nil {
		t.Fatalf("ImportSyncobjFD: %v", err)
	}
	defer node.DestroySyncobj(tlAlias)

	// 3. Query initial timeline value (0) and verify non-blocking wait times out.
	pts, err := node.TimelineQuery([]dmabuf.SyncobjHandle{tl}, false)
	if err != nil {
		t.Fatalf("TimelineQuery: %v", err)
	}
	if len(pts) != 1 || pts[0] != 0 {
		t.Fatalf("initial timeline point = %v, want [0]", pts)
	}

	_, err = node.TimelineWait([]dmabuf.SyncobjHandle{tl}, []uint64{5}, 0, dmabuf.SyncobjWaitAll|dmabuf.SyncobjWaitForSubmit)
	if !dmabuf.IsTimeout(err) {
		t.Fatalf("expected timeout waiting on unsubmitted point 5, got %v", err)
	}

	// 4. Wire eventfd to point 5, signal point 5 via the imported alias handle,
	//    and verify eventfd fires + TimelineQuery & TimelineWait observe point 5.
	efd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatalf("Eventfd: %v", err)
	}
	defer unix.Close(efd)

	if err := node.RegisterEventFD(tl, 5, efd, false); err != nil {
		t.Fatalf("RegisterEventFD: %v", err)
	}

	if err := node.TimelineSignal([]dmabuf.SyncobjHandle{tlAlias}, []uint64{5}); err != nil {
		t.Fatalf("TimelineSignal: %v", err)
	}

	var efdBuf [8]byte
	if n, err := unix.Read(efd, efdBuf[:]); err != nil || n != 8 {
		t.Fatalf("eventfd read after signal failed: n=%d err=%v", n, err)
	}
	if val := binary.LittleEndian.Uint64(efdBuf[:]); val == 0 {
		t.Fatalf("expected non-zero eventfd counter, got 0")
	}

	pts, err = node.TimelineQuery([]dmabuf.SyncobjHandle{tl}, false)
	if err != nil || pts[0] != 5 {
		t.Fatalf("TimelineQuery after signal = %v (err=%v), want [5]", pts, err)
	}
	if _, err := node.TimelineWait([]dmabuf.SyncobjHandle{tl}, []uint64{5}, 0, dmabuf.SyncobjWaitAvailable); err != nil {
		t.Fatalf("TimelineWait(WAIT_AVAILABLE) failed: %v", err)
	}

	// 5. Transfer point 5 -> binary scratch -> export Linux sync_file -> re-import -> transfer to point 9.
	if err := node.Transfer(scratch, 0, tl, 5); err != nil {
		t.Fatalf("Transfer(tl@5 -> scratch): %v", err)
	}
	syncFileFD, err := node.ExportSyncFile(scratch)
	if err != nil {
		t.Fatalf("ExportSyncFile: %v", err)
	}
	defer unix.Close(syncFileFD)

	scratch2, err := node.CreateSyncobj(false)
	if err != nil {
		t.Fatalf("CreateSyncobj(scratch2): %v", err)
	}
	defer node.DestroySyncobj(scratch2)

	if err := node.ImportSyncFile(scratch2, syncFileFD); err != nil {
		t.Fatalf("ImportSyncFile: %v", err)
	}
	if err := node.Transfer(tl, 9, scratch2, 0); err != nil {
		t.Fatalf("Transfer(scratch2 -> tl@9): %v", err)
	}
	pts, err = node.TimelineQuery([]dmabuf.SyncobjHandle{tl}, false)
	if err != nil || pts[0] != 9 {
		t.Fatalf("TimelineQuery after sync_file roundtrip = %v (err=%v), want [9]", pts, err)
	}

	t.Logf("DRM syncobj kernel ioctls PASSED on %s (create/export/import/eventfd/signal/transfer/sync_file)", renderPath)
}

func TestLiveDMABufFeedbackAndRenderNode(t *testing.T) {
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == "" {
		t.Skip("no live Wayland display available")
	}

	conn, err := wire.Connect(wlx.Options{})
	if err != nil {
		t.Fatalf("wire.Connect: %v", err)
	}
	defer conn.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}

	var compName, dmName, dmVer uint32
	reg.SetListener(core.RegistryListener{
		Global: func(name uint32, iface string, version uint32) {
			switch iface {
			case core.CompositorInterface.Name:
				compName = name
			case wp.LinuxDmabufV1Interface.Name:
				dmName = name
				dmVer = version
			}
		},
	})
	if err := conn.Roundtrip(); err != nil {
		t.Fatalf("registry Roundtrip: %v", err)
	}
	if dmName == 0 || dmVer < 4 {
		t.Skipf("compositor does not advertise zwp_linux_dmabuf_v1 >= 4 (v%d)", dmVer)
	}

	dmObj, err := reg.Bind(dmName, &wp.LinuxDmabufV1Interface, 4)
	if err != nil {
		t.Fatalf("Bind dmabuf: %v", err)
	}
	dm := wp.LinuxDmabufV1FromObject(dmObj)
	defer dm.Destroy()

	updates := 0
	watcher, err := dmabuf.WatchDefaultFeedback(dm, func(fb *dmabuf.Feedback) {
		updates++
	})
	if err != nil {
		t.Fatalf("WatchDefaultFeedback: %v", err)
	}
	defer watcher.Close()

	if err := conn.Roundtrip(); err != nil {
		t.Fatalf("feedback Roundtrip: %v", err)
	}

	fb := watcher.Current()
	if fb == nil || updates == 0 {
		t.Fatalf("expected feedback snapshot after roundtrip (updates=%d)", updates)
	}
	if fb.MainDevice == 0 || len(fb.Tranches) == 0 {
		t.Fatalf("incomplete feedback: main_device=%s tranches=%d", fb.MainDevice, len(fb.Tranches))
	}

	// Resolve and open the matching DRM render node directly from Wayland main_device.
	node, err := dmabuf.OpenRenderNodeForDevice(fb.MainDevice)
	if err != nil {
		t.Fatalf("OpenRenderNodeForDevice(%s): %v", fb.MainDevice, err)
	}
	defer node.Close()

	argbMods := fb.ModifiersFor(dmabuf.FormatARGB8888, fb.MainDevice)
	xrgbMods := fb.ModifiersFor(dmabuf.FormatXRGB8888, fb.MainDevice)
	if len(argbMods) == 0 && len(xrgbMods) == 0 {
		t.Fatalf("no ARGB8888/XRGB8888 modifiers found in feedback tranches")
	}

	// Also verify per-surface feedback watcher on a real wl_surface.
	if compName != 0 {
		compObj, err := reg.Bind(compName, &core.CompositorInterface, 4)
		if err != nil {
			t.Fatalf("Bind compositor: %v", err)
		}
		surf, err := core.CompositorFromObject(compObj).CreateSurface()
		if err != nil {
			t.Fatalf("CreateSurface: %v", err)
		}
		defer surf.Destroy()

		sw, err := dmabuf.WatchSurfaceFeedback(dm, surf, nil)
		if err != nil {
			t.Fatalf("WatchSurfaceFeedback: %v", err)
		}
		defer sw.Close()
		if err := conn.Roundtrip(); err != nil {
			t.Fatalf("surface feedback Roundtrip: %v", err)
		}
		if sw.Current() == nil {
			t.Fatalf("surface feedback did not deliver Done")
		}
	}

	// Verify libwayland-client.so was NEVER loaded!
	maps, err := os.ReadFile("/proc/self/maps")
	if err == nil && strings.Contains(string(maps), "libwayland-client") {
		t.Fatalf("libwayland-client.so unexpectedly loaded in pure-Go dmabuf test!")
	}

	t.Logf("live dmabuf feedback on wire PASSED: main_device=%s -> %s, tranches=%d, ARGB8888 mods=%d, XRGB8888 mods=%d",
		fb.MainDevice, node.Path(), len(fb.Tranches), len(argbMods), len(xrgbMods))
}
