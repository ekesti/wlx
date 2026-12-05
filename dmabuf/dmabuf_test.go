//go:build linux && (amd64 || arm64)

package dmabuf_test

import (
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"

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

	_, err = node.TimelineWait([]dmabuf.SyncobjHandle{tl}, []uint64{5}, dmabuf.MonotonicDeadline(5*time.Millisecond), dmabuf.SyncobjWaitAll|dmabuf.SyncobjWaitForSubmit)
	if !dmabuf.IsTimeout(err) {
		t.Fatalf("expected timeout waiting 5ms on unsubmitted point 5, got %v", err)
	}
	_, err = node.TimelineWait([]dmabuf.SyncobjHandle{tl}, []uint64{5}, 0, dmabuf.SyncobjWaitAvailable)
	if !dmabuf.IsTimeout(err) {
		t.Fatalf("expected timeout polling WAIT_AVAILABLE on unsubmitted point 5, got %v", err)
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

func TestDMABufValidationAndShortFormatTableNoSIGBUS(t *testing.T) {
	// >4 planes must be rejected before hitting the compositor.
	if _, err := dmabuf.CreateBufferImmed(wp.LinuxDmabufV1{}, dmabuf.BufferDesc{
		Width:  64,
		Height: 64,
		Planes: make([]dmabuf.Plane, 5),
	}); err == nil {
		t.Fatalf("expected error for >4 planes")
	}

	// Short format_table FD claiming size=4096 must not SIGBUS!
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	serverFD := fds[1]
	defer unix.Close(serverFD)

	conn, err := wire.ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	dmObj, _ := reg.Bind(1, &wp.LinuxDmabufV1Interface, 4)
	dm := wp.LinuxDmabufV1FromObject(dmObj)

	w, err := dmabuf.WatchDefaultFeedback(dm, nil)
	if err != nil {
		t.Fatalf("WatchDefaultFeedback: %v", err)
	}
	defer w.Close()
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Create a 4-byte memfd, then send format_table(fd, size=4096) + done()!
	shortFD, err := unix.MemfdCreate("short-table", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("MemfdCreate: %v", err)
	}
	_, _ = unix.Write(shortFD, []byte{1, 2, 3, 4})
	defer unix.Close(shortFD)

	// Feedback object ID is 4 (1=display, 2=registry, 3=dmabuf, 4=feedback).
	var msg []byte
	// format_table (opcode 1): fd (in cmsg) + uint32 size=4096
	msg = binary.LittleEndian.AppendUint32(msg, 4)
	msg = binary.LittleEndian.AppendUint32(msg, (12<<16)|1)
	msg = binary.LittleEndian.AppendUint32(msg, 4096)
	// done (opcode 0): 0 args
	msg = binary.LittleEndian.AppendUint32(msg, 4)
	msg = binary.LittleEndian.AppendUint32(msg, (8<<16)|0)

	oob := unix.UnixRights(shortFD)
	if _, err := unix.SendmsgN(serverFD, msg, oob, nil, unix.MSG_NOSIGNAL); err != nil {
		t.Fatalf("sendmsg: %v", err)
	}
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if w.Current() == nil {
		t.Fatalf("expected Done snapshot even when short format_table was safely skipped")
	}

	// Closing Surface makes subsequent RegisterSlot/Present return ErrDestroyed.
	dmSurf, err := dmabuf.NewSurface(core.Surface{}, dm, wp.LinuxDrmSyncobjManagerV1{}, nil)
	if err != nil {
		t.Fatalf("NewSurface: %v", err)
	}
	dmSurf.Close()
	if _, err := dmSurf.RegisterSlot(dmabuf.BufferDesc{Width: 16, Height: 16, Planes: []dmabuf.Plane{{FD: 0}}}); err != wlx.ErrDestroyed {
		t.Fatalf("RegisterSlot after Close = %v, want ErrDestroyed", err)
	}

	// Feedback.PreferredDevice prefers the sampling tranche over scanout-only for dmabuf v6 (MainDevice == 0).
	fbV6 := &dmabuf.Feedback{
		Tranches: []dmabuf.Tranche{
			{TargetDevice: dmabuf.DevID(unix.Mkdev(226, 129)), Flags: wp.LinuxDmabufFeedbackV1TrancheFlagsScanout},
			{TargetDevice: dmabuf.DevID(unix.Mkdev(226, 128)), Flags: wp.LinuxDmabufFeedbackV1TrancheFlagsSampling},
		},
	}
	if got := fbV6.PreferredDevice(); got != dmabuf.DevID(unix.Mkdev(226, 128)) {
		t.Fatalf("PreferredDevice() = %v, want sampling device 226:128", got)
	}
}

func TestMergeSyncFilesKernel(t *testing.T) {
	path, err := dmabuf.FindRenderNode(0)
	if err != nil {
		t.Skipf("no DRM render node: %v", err)
	}
	node, err := dmabuf.OpenRenderNode(path)
	if err != nil {
		t.Skipf("open %s: %v", path, err)
	}
	defer node.Close()

	h1, err := node.CreateSyncobj(true)
	if err != nil {
		t.Fatalf("CreateSyncobj 1: %v", err)
	}
	defer node.DestroySyncobj(h1)
	h2, err := node.CreateSyncobj(true)
	if err != nil {
		t.Fatalf("CreateSyncobj 2: %v", err)
	}
	defer node.DestroySyncobj(h2)

	sf1, err := node.ExportSyncFile(h1)
	if err != nil {
		t.Fatalf("ExportSyncFile 1: %v", err)
	}
	defer unix.Close(sf1)
	sf2, err := node.ExportSyncFile(h2)
	if err != nil {
		t.Fatalf("ExportSyncFile 2: %v", err)
	}
	defer unix.Close(sf2)

	merged, err := dmabuf.MergeSyncFiles(sf1, sf2)
	if err != nil {
		t.Fatalf("MergeSyncFiles: %v", err)
	}
	_ = unix.Close(merged)
}
