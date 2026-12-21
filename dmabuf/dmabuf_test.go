//go:build linux && (amd64 || arm64)

package dmabuf_test

import (
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/dmabuf"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wp"
	"ekesti.dev/wlx/wire"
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
	msg = binary.LittleEndian.AppendUint32(msg, 8<<16)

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

func makeFormatTableFD(t *testing.T, entries []dmabuf.FormatModifier) int {
	t.Helper()
	fd, err := unix.MemfdCreate("fmt-table", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("MemfdCreate: %v", err)
	}
	raw := make([]byte, len(entries)*16)
	for i, e := range entries {
		off := i * 16
		binary.LittleEndian.PutUint32(raw[off:off+4], e.Format)
		binary.LittleEndian.PutUint64(raw[off+8:off+16], e.Modifier)
	}
	if _, err := unix.Write(fd, raw); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("Write format table: %v", err)
	}
	// Deliberately leave FD offset at EOF to verify positional Pread works.
	return fd
}

func sendFeedbackEvents(t *testing.T, serverFD int, fbID uint32, tableFD int, tableSize uint32, indices []uint16) {
	t.Helper()
	var msg []byte
	var oob []byte
	if tableFD >= 0 {
		// format_table (opcode 1): fd (in cmsg) + uint32 size
		msg = binary.LittleEndian.AppendUint32(msg, fbID)
		msg = binary.LittleEndian.AppendUint32(msg, (12<<16)|1)
		msg = binary.LittleEndian.AppendUint32(msg, tableSize)
		oob = unix.UnixRights(tableFD)
	}
	if len(indices) > 0 {
		// tranche_formats (opcode 5): wl_array of uint16 indices
		arrBytes := make([]byte, len(indices)*2)
		for i, idx := range indices {
			binary.LittleEndian.PutUint16(arrBytes[i*2:], idx)
		}
		padLen := (len(arrBytes) + 3) &^ 3
		msgLen := uint32(8 + 4 + padLen)
		msg = binary.LittleEndian.AppendUint32(msg, fbID)
		msg = binary.LittleEndian.AppendUint32(msg, (msgLen<<16)|5)
		msg = binary.LittleEndian.AppendUint32(msg, uint32(len(arrBytes)))
		msg = append(msg, arrBytes...)
		for i := len(arrBytes); i < padLen; i++ {
			msg = append(msg, 0)
		}
		// tranche_done (opcode 3)
		msg = binary.LittleEndian.AppendUint32(msg, fbID)
		msg = binary.LittleEndian.AppendUint32(msg, (8<<16)|3)
	}
	// done (opcode 0)
	msg = binary.LittleEndian.AppendUint32(msg, fbID)
	msg = binary.LittleEndian.AppendUint32(msg, 8<<16)

	if _, err := unix.SendmsgN(serverFD, msg, oob, nil, unix.MSG_NOSIGNAL); err != nil {
		t.Fatalf("SendmsgN: %v", err)
	}
}

func TestFeedbackInvalidFormatTableInvalidatesStaleTable(t *testing.T) {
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

	const fbID = 4 // 1=display, 2=registry, 3=dmabuf, 4=feedback

	// 1. Send valid format_table with 2 entries, non-zero FD offset.
	validFD := makeFormatTableFD(t, []dmabuf.FormatModifier{
		{Format: dmabuf.FormatARGB8888, Modifier: dmabuf.ModifierLinear},
		{Format: dmabuf.FormatXRGB8888, Modifier: dmabuf.ModifierLinear},
	})
	sendFeedbackEvents(t, serverFD, fbID, validFD, 32, []uint16{0, 1})
	_ = unix.Close(validFD)

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents 1: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending 1: %v", err)
	}
	fb := w.Current()
	if fb == nil || !fb.Supports(dmabuf.FormatARGB8888, dmabuf.ModifierLinear) || !fb.Supports(dmabuf.FormatXRGB8888, dmabuf.ModifierLinear) {
		t.Fatalf("initial valid feedback missing expected formats: %+v", fb)
	}

	// 2. Send invalid format_table updates (truncated, misaligned, oversized, zero)
	//    and confirm each invalidates the previous table instead of resolving
	//    subsequent tranche indices [0, 1] against stale entries.
	badCases := []struct {
		name      string
		fileBytes int
		declSize  uint32
	}{
		{name: "truncated", fileBytes: 8, declSize: 32},
		{name: "misaligned", fileBytes: 15, declSize: 15},
		{name: "zero_size", fileBytes: 16, declSize: 0},
		{name: "oversized", fileBytes: 32, declSize: (16 << 20) + 16},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			// Re-seed valid table before each bad case so every subtest proves stale invalidation.
			seedFD := makeFormatTableFD(t, []dmabuf.FormatModifier{
				{Format: dmabuf.FormatARGB8888, Modifier: dmabuf.ModifierLinear},
			})
			sendFeedbackEvents(t, serverFD, fbID, seedFD, 16, []uint16{0})
			_ = unix.Close(seedFD)
			if err := conn.ReadEvents(); err != nil {
				t.Fatalf("ReadEvents seed: %v", err)
			}
			if err := conn.DispatchPending(); err != nil {
				t.Fatalf("DispatchPending seed: %v", err)
			}
			if !w.Current().Supports(dmabuf.FormatARGB8888, dmabuf.ModifierLinear) {
				t.Fatalf("seed table did not populate ARGB8888")
			}

			badFD, err := unix.MemfdCreate("bad-table", unix.MFD_CLOEXEC)
			if err != nil {
				t.Fatalf("MemfdCreate: %v", err)
			}
			if tc.fileBytes > 0 {
				_, _ = unix.Write(badFD, make([]byte, tc.fileBytes))
			}
			sendFeedbackEvents(t, serverFD, fbID, badFD, tc.declSize, []uint16{0})
			_ = unix.Close(badFD)

			if err := conn.ReadEvents(); err != nil {
				t.Fatalf("ReadEvents bad: %v", err)
			}
			if err := conn.DispatchPending(); err != nil {
				t.Fatalf("DispatchPending bad: %v", err)
			}
			snap := w.Current()
			if snap == nil {
				t.Fatalf("expected Done snapshot")
			}
			if snap.Supports(dmabuf.FormatARGB8888, dmabuf.ModifierLinear) {
				t.Fatalf("stale format table entry leaked after invalid %s format_table!", tc.name)
			}
			if len(snap.Tranches) != 1 || len(snap.Tranches[0].Formats) != 0 {
				t.Fatalf("expected empty tranche formats after invalid table, got %+v", snap.Tranches)
			}
		})
	}

	// 3. Recovery: a subsequent valid format_table populates new formats cleanly.
	recFD := makeFormatTableFD(t, []dmabuf.FormatModifier{
		{Format: dmabuf.FormatABGR8888, Modifier: dmabuf.ModifierInvalid},
	})
	sendFeedbackEvents(t, serverFD, fbID, recFD, 16, []uint16{0})
	_ = unix.Close(recFD)
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents recovery: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending recovery: %v", err)
	}
	if !w.Current().Supports(dmabuf.FormatABGR8888, dmabuf.ModifierInvalid) {
		t.Fatalf("recovery format_table not applied: %+v", w.Current())
	}
}

type fakeDMABufServerResult struct {
	sawCreate             bool
	paramsDestroyedBefore bool
	paramsDestroyedAfter  bool
	replySent             bool
	err                   error
}

// runFakeDMABufServer handles one or more async zwp_linux_buffer_params_v1.create
// cycles plus wl_display.sync roundtrips on serverFD until serverFD closes.
func runFakeDMABufServer(serverFD int, dmabufID uint32, failCreate bool) <-chan fakeDMABufServerResult {
	ch := make(chan fakeDMABufServerResult, 1)
	go func() {
		var res fakeDMABufServerResult
		var buf []byte
		var pendingFDs []int
		closeAllPending := func() {
			for _, fd := range pendingFDs {
				_ = unix.Close(fd)
			}
			pendingFDs = nil
		}
		defer closeAllPending()

		var paramsID uint32
		nextServerBufID := uint32(0xff000001)
		tmp := make([]byte, 4096)
		oob := make([]byte, unix.CmsgSpace(4*16))

		for {
			n, oobn, _, _, err := unix.Recvmsg(serverFD, tmp, oob, 0)
			if err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				res.err = err
				ch <- res
				return
			}
			if n == 0 {
				ch <- res
				return
			}
			if oobn > 0 {
				cmsgs, cerr := unix.ParseSocketControlMessage(oob[:oobn])
				if cerr == nil {
					for _, cm := range cmsgs {
						if rfds, rerr := unix.ParseUnixRights(&cm); rerr == nil {
							pendingFDs = append(pendingFDs, rfds...)
						}
					}
				}
			}
			buf = append(buf, tmp[:n]...)

			for len(buf) >= 8 {
				objID := binary.LittleEndian.Uint32(buf[0:4])
				word := binary.LittleEndian.Uint32(buf[4:8])
				size := int(word >> 16)
				opcode := uint16(word & 0xffff)
				if size < 8 || len(buf) < size {
					break
				}
				payload := buf[8:size]
				buf = buf[size:]

				switch {
				case objID == 1 && opcode == 0: // wl_display.sync(new_id cb)
					cbID := binary.LittleEndian.Uint32(payload[0:4])
					var reply []byte
					// wl_callback.done(0)
					reply = binary.LittleEndian.AppendUint32(reply, cbID)
					reply = binary.LittleEndian.AppendUint32(reply, 12<<16)
					reply = binary.LittleEndian.AppendUint32(reply, 0)
					// wl_display.delete_id(cbID)
					reply = binary.LittleEndian.AppendUint32(reply, 1)
					reply = binary.LittleEndian.AppendUint32(reply, (12<<16)|1)
					reply = binary.LittleEndian.AppendUint32(reply, cbID)
					_, _ = unix.Write(serverFD, reply)

				case objID == dmabufID && opcode == 1: // zwp_linux_dmabuf_v1.create_params(new_id)
					paramsID = binary.LittleEndian.Uint32(payload[0:4])

				case paramsID != 0 && objID == paramsID && opcode == 1: // params.add(fd, ...)
					if len(pendingFDs) > 0 {
						_ = unix.Close(pendingFDs[0])
						pendingFDs = pendingFDs[1:]
					}

				case paramsID != 0 && objID == paramsID && opcode == 2: // params.create(...)
					res.sawCreate = true
					var reply []byte
					if failCreate {
						// zwp_linux_buffer_params_v1.failed (opcode 1)
						reply = binary.LittleEndian.AppendUint32(reply, paramsID)
						reply = binary.LittleEndian.AppendUint32(reply, (8<<16)|1)
					} else {
						// zwp_linux_buffer_params_v1.created (opcode 0, new_id)
						reply = binary.LittleEndian.AppendUint32(reply, paramsID)
						reply = binary.LittleEndian.AppendUint32(reply, 12<<16)
						reply = binary.LittleEndian.AppendUint32(reply, nextServerBufID)
						nextServerBufID++
					}
					res.replySent = true
					_, _ = unix.Write(serverFD, reply)

				case paramsID != 0 && objID == paramsID && opcode == 0: // params.destroy()
					if !res.replySent {
						res.paramsDestroyedBefore = true
					} else {
						res.paramsDestroyedAfter = true
					}
					var del []byte
					del = binary.LittleEndian.AppendUint32(del, 1)
					del = binary.LittleEndian.AppendUint32(del, (12<<16)|1)
					del = binary.LittleEndian.AppendUint32(del, paramsID)
					_, _ = unix.Write(serverFD, del)
				}
			}
		}
	}()
	return ch
}

func makeDummyPlaneFD(t *testing.T) int {
	t.Helper()
	fd, err := unix.MemfdCreate("dummy-dmabuf", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("MemfdCreate: %v", err)
	}
	if err := unix.Ftruncate(fd, 4096); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("Ftruncate: %v", err)
	}
	return fd
}

func TestCreateBufferAsyncCreatedAndFailed(t *testing.T) {
	for _, failCreate := range []bool{false, true} {
		name := "created"
		if failCreate {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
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

			disp := core.DisplayFromObject(conn.Display())
			reg, _ := disp.GetRegistry()
			// Bind v1 to verify CreateBuffer works even without create_immed (v2+).
			dmObj, _ := reg.Bind(1, &wp.LinuxDmabufV1Interface, 1)
			dm := wp.LinuxDmabufV1FromObject(dmObj)

			srvCh := runFakeDMABufServer(serverFD, dm.ID(), failCreate)

			planeFD := makeDummyPlaneFD(t)
			defer unix.Close(planeFD)

			desc := dmabuf.BufferDesc{
				Width:    64,
				Height:   64,
				Format:   dmabuf.FormatARGB8888,
				Modifier: dmabuf.ModifierLinear,
				Planes:   []dmabuf.Plane{{FD: planeFD, Offset: 0, Stride: 64 * 4}},
			}

			buf, err := dmabuf.CreateBuffer(dm, desc)
			// Flush params.destroy() queued by the Created/Failed callback.
			_ = conn.Flush()
			_ = conn.Close()

			res := <-srvCh
			if !res.sawCreate {
				t.Fatalf("server never saw params.create")
			}
			if res.paramsDestroyedBefore {
				t.Fatalf("params was destroyed BEFORE server emitted created/failed")
			}
			if !res.paramsDestroyedAfter {
				t.Fatalf("params was not destroyed AFTER server emitted created/failed")
			}

			if failCreate {
				if !errors.Is(err, dmabuf.ErrImportFailed) {
					t.Fatalf("CreateBuffer on failed = %v, want ErrImportFailed", err)
				}
				if !buf.IsZero() {
					t.Fatalf("expected zero core.Buffer on failed import")
				}
			} else {
				if err != nil {
					t.Fatalf("CreateBuffer on created = %v, want nil", err)
				}
				if buf.IsZero() || buf.ID() != 0xff000001 {
					t.Fatalf("CreateBuffer returned unexpected buffer id=%#x", buf.ID())
				}
			}
		})
	}
}

func TestSurfaceRegisterSlotRejectsImportFailure(t *testing.T) {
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

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	compObj, _ := reg.Bind(1, &core.CompositorInterface, 4)
	dmObj, _ := reg.Bind(2, &wp.LinuxDmabufV1Interface, 4)
	surf, _ := core.CompositorFromObject(compObj).CreateSurface()
	dm := wp.LinuxDmabufV1FromObject(dmObj)

	dmSurf, err := dmabuf.NewSurface(surf, dm, wp.LinuxDrmSyncobjManagerV1{}, nil)
	if err != nil {
		t.Fatalf("NewSurface: %v", err)
	}
	defer dmSurf.Close()

	srvCh := runFakeDMABufServer(serverFD, dm.ID(), true)
	planeFD := makeDummyPlaneFD(t)
	defer unix.Close(planeFD)

	sl, err := dmSurf.RegisterSlot(dmabuf.BufferDesc{
		Width:    32,
		Height:   32,
		Format:   dmabuf.FormatARGB8888,
		Modifier: dmabuf.ModifierLinear,
		Planes:   []dmabuf.Plane{{FD: planeFD, Stride: 32 * 4}},
	})
	_ = conn.Flush()
	_ = conn.Close()
	res := <-srvCh

	if !errors.Is(err, dmabuf.ErrImportFailed) || sl != nil {
		t.Fatalf("RegisterSlot on failed import = (sl=%v, err=%v), want (nil, ErrImportFailed)", sl, err)
	}
	if res.paramsDestroyedBefore || !res.paramsDestroyedAfter {
		t.Fatalf("unexpected params destroy timing: before=%v after=%v", res.paramsDestroyedBefore, res.paramsDestroyedAfter)
	}
}

func TestSurfaceSlotOwnershipAndLifecycleEnforcement(t *testing.T) {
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
	compObj, _ := reg.Bind(1, &core.CompositorInterface, 4)
	dmObj, _ := reg.Bind(2, &wp.LinuxDmabufV1Interface, 4)
	syncObj, _ := reg.Bind(3, &wp.LinuxDrmSyncobjManagerV1Interface, 1)

	comp := core.CompositorFromObject(compObj)
	dm := wp.LinuxDmabufV1FromObject(dmObj)
	syncMgr := wp.LinuxDrmSyncobjManagerV1FromObject(syncObj)

	surfA, _ := comp.CreateSurface()
	surfB, _ := comp.CreateSurface()

	dmSurfA, err := dmabuf.NewSurface(surfA, dm, wp.LinuxDrmSyncobjManagerV1{}, nil)
	if err != nil {
		t.Fatalf("NewSurface A (implicit): %v", err)
	}
	defer dmSurfA.Close()

	dmSurfB, err := dmabuf.NewSurface(surfB, dm, wp.LinuxDrmSyncobjManagerV1{}, nil)
	if err != nil {
		t.Fatalf("NewSurface B (implicit): %v", err)
	}
	defer dmSurfB.Close()

	planeFD := makeDummyPlaneFD(t)
	defer unix.Close(planeFD)
	desc := dmabuf.BufferDesc{
		Width:    16,
		Height:   16,
		Format:   dmabuf.FormatARGB8888,
		Modifier: dmabuf.ModifierLinear,
		Planes:   []dmabuf.Plane{{FD: planeFD, Stride: 16 * 4}},
	}

	slotA, err := dmSurfA.RegisterSlotImmed(desc)
	if err != nil {
		t.Fatalf("RegisterSlotImmed A: %v", err)
	}
	defer dmSurfA.DestroySlot(slotA)

	// 1. Nil and zero-value slots rejected.
	if _, _, err := dmSurfA.AcquireWaitSyncFile(nil, 0); !errors.Is(err, dmabuf.ErrSlotOwnership) {
		t.Fatalf("AcquireWaitSyncFile(nil) = %v, want ErrSlotOwnership", err)
	}
	if err := dmSurfA.Present(nil, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotOwnership) {
		t.Fatalf("Present(nil) = %v, want ErrSlotOwnership", err)
	}
	if err := dmSurfA.Present(&dmabuf.Slot{}, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotOwnership) {
		t.Fatalf("Present(&Slot{}) = %v, want ErrSlotOwnership", err)
	}

	// 2. Cross-surface rejection (implicit A slot passed to implicit B).
	if _, _, err := dmSurfB.AcquireWaitSyncFile(slotA, 0); !errors.Is(err, dmabuf.ErrSlotOwnership) {
		t.Fatalf("cross-surface AcquireWaitSyncFile = %v, want ErrSlotOwnership", err)
	}
	if err := dmSurfB.Present(slotA, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotOwnership) {
		t.Fatalf("cross-surface Present = %v, want ErrSlotOwnership", err)
	}

	// Cross-surface DestroySlot and CancelAcquire must not touch slotA.
	dmSurfB.DestroySlot(slotA)

	// 3. Implicit-vs-explicit cross-surface rejection (must NOT dereference nil releaseTL!).
	if renderPath, rerr := dmabuf.FindRenderNode(0); rerr == nil {
		if node, nerr := dmabuf.OpenRenderNode(renderPath); nerr == nil {
			defer node.Close()
			surfExp, _ := comp.CreateSurface()
			dmSurfExp, serr := dmabuf.NewSurface(surfExp, dm, syncMgr, node)
			if serr != nil {
				t.Fatalf("NewSurface explicit: %v", serr)
			}
			defer dmSurfExp.Close()

			if _, _, err := dmSurfExp.AcquireWaitSyncFile(slotA, 0); !errors.Is(err, dmabuf.ErrSlotOwnership) {
				t.Fatalf("implicit slot on explicit AcquireWaitSyncFile = %v, want ErrSlotOwnership", err)
			}
			if err := dmSurfExp.Present(slotA, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotOwnership) {
				t.Fatalf("implicit slot on explicit Present = %v, want ErrSlotOwnership", err)
			}

			slotExp, rerr := dmSurfExp.RegisterSlotImmed(desc)
			if rerr != nil {
				t.Fatalf("RegisterSlotImmed explicit: %v", rerr)
			}
			defer dmSurfExp.DestroySlot(slotExp)
			if _, _, err := dmSurfA.AcquireWaitSyncFile(slotExp, 0); !errors.Is(err, dmabuf.ErrSlotOwnership) {
				t.Fatalf("explicit slot on implicit AcquireWaitSyncFile = %v, want ErrSlotOwnership", err)
			}
			if err := dmSurfA.Present(slotExp, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotOwnership) {
				t.Fatalf("explicit slot on implicit Present = %v, want ErrSlotOwnership", err)
			}
		}
	}

	// 4. Present before AcquireWaitSyncFile must fail with ErrSlotNotAcquired.
	if err := dmSurfA.Present(slotA, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotNotAcquired) {
		t.Fatalf("Present before acquire = %v, want ErrSlotNotAcquired", err)
	}

	// 5. Acquire -> CancelAcquire -> Present must fail with ErrSlotNotAcquired.
	fd, ready, err := dmSurfA.AcquireWaitSyncFile(slotA, 0)
	if err != nil || !ready {
		t.Fatalf("AcquireWaitSyncFile 1 = (fd=%d, ready=%v, err=%v)", fd, ready, err)
	}
	if fd >= 0 {
		_ = unix.Close(fd)
	}
	// Foreign CancelAcquire must be ignored; slot remains acquired.
	dmSurfB.CancelAcquire(slotA)
	if _, readyAgain, err := dmSurfA.AcquireWaitSyncFile(slotA, 0); err != nil || readyAgain {
		t.Fatalf("AcquireWaitSyncFile while already acquired = (ready=%v, err=%v), want (false, nil)", readyAgain, err)
	}
	dmSurfA.CancelAcquire(slotA)
	if err := dmSurfA.Present(slotA, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotNotAcquired) {
		t.Fatalf("Present after CancelAcquire = %v, want ErrSlotNotAcquired", err)
	}

	// 6. Acquire -> Present succeeds; re-Present while submitted/busy fails with ErrSlotBusy.
	fd, ready, err = dmSurfA.AcquireWaitSyncFile(slotA, 0)
	if err != nil || !ready {
		t.Fatalf("AcquireWaitSyncFile 2 = (fd=%d, ready=%v, err=%v)", fd, ready, err)
	}
	if fd >= 0 {
		_ = unix.Close(fd)
	}
	if err := dmSurfA.Present(slotA, 16, 16, -1); err != nil {
		t.Fatalf("Present 1: %v", err)
	}
	if !slotA.Busy() {
		t.Fatalf("expected implicit slotA.Busy() == true after Present")
	}
	if err := dmSurfA.Present(slotA, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotBusy) {
		t.Fatalf("re-Present while busy = %v, want ErrSlotBusy", err)
	}

	// Deliver wl_buffer.release (opcode 0) for slotA.
	var relMsg []byte
	relMsg = binary.LittleEndian.AppendUint32(relMsg, slotA.WL.ID())
	relMsg = binary.LittleEndian.AppendUint32(relMsg, 8<<16)
	if _, err := unix.Write(serverFD, relMsg); err != nil {
		t.Fatalf("write wl_buffer.release: %v", err)
	}
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if slotA.Busy() {
		t.Fatalf("expected slotA.Busy() == false after wl_buffer.release")
	}
	// Still requires AcquireWaitSyncFile before next Present.
	if err := dmSurfA.Present(slotA, 16, 16, -1); !errors.Is(err, dmabuf.ErrSlotNotAcquired) {
		t.Fatalf("Present after release without re-acquire = %v, want ErrSlotNotAcquired", err)
	}

	// 7. Destroyed slot rejected by both AcquireWaitSyncFile and Present.
	dmSurfA.DestroySlot(slotA)
	if _, _, err := dmSurfA.AcquireWaitSyncFile(slotA, 0); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("AcquireWaitSyncFile destroyed = %v, want ErrDestroyed", err)
	}
	if err := dmSurfA.Present(slotA, 16, 16, -1); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("Present destroyed = %v, want ErrDestroyed", err)
	}
}

// syncFileInfo mirrors struct sync_file_info from <linux/sync_file.h>.
type syncFileInfo struct {
	name          [32]byte
	status        int32
	flags         uint32
	numFences     uint32
	pad           uint32
	syncFenceInfo uint64
}

func querySyncFileName(t *testing.T, fd int) string {
	t.Helper()
	const iocRW = 3
	req := (uintptr(iocRW) << 30) | (unsafe.Sizeof(syncFileInfo{}) << 16) | (uintptr('>') << 8) | 4
	var info syncFileInfo
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&info)))
	if errno != 0 {
		t.Fatalf("SYNC_IOC_FILE_INFO: %v", errno)
	}
	n := 0
	for n < len(info.name) && info.name[n] != 0 {
		n++
	}
	return string(info.name[:n])
}

func TestExplicitSyncTimelineExportAndMergeHelper(t *testing.T) {
	path, err := dmabuf.FindRenderNode(0)
	if err != nil {
		t.Skipf("no DRM render node: %v", err)
	}
	node, err := dmabuf.OpenRenderNode(path)
	if err != nil {
		t.Skipf("open %s: %v", path, err)
	}
	defer node.Close()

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

	reg, _ := core.DisplayFromObject(conn.Display()).GetRegistry()
	syncObj, _ := reg.Bind(1, &wp.LinuxDrmSyncobjManagerV1Interface, 1)
	syncMgr := wp.LinuxDrmSyncobjManagerV1FromObject(syncObj)

	tl, err := dmabuf.NewTimeline(node, syncMgr)
	if err != nil {
		t.Fatalf("NewTimeline: %v", err)
	}
	defer tl.Close()

	// Signal point 1 and attach a second point 2; verify exporting point 1 works
	// independently and produces a valid sync_file.
	pt1 := tl.NextPoint()
	if err := node.TimelineSignal([]dmabuf.SyncobjHandle{tl.Handle()}, []uint64{pt1}); err != nil {
		t.Fatalf("TimelineSignal pt1: %v", err)
	}
	sf1, err := tl.ExportPointSyncFile(pt1, 0)
	if err != nil {
		t.Fatalf("ExportPointSyncFile(pt1): %v", err)
	}
	defer unix.Close(sf1)

	pt2, err := tl.AttachSyncFile(sf1)
	if err != nil {
		t.Fatalf("AttachSyncFile: %v", err)
	}
	sf2, err := tl.ExportPointSyncFile(pt2, 0)
	if err != nil {
		t.Fatalf("ExportPointSyncFile(pt2): %v", err)
	}
	defer unix.Close(sf2)

	merged, err := dmabuf.MergeSyncFiles(sf1, sf2)
	if err != nil {
		t.Fatalf("MergeSyncFiles: %v", err)
	}
	defer unix.Close(merged)
	if got := querySyncFileName(t, merged); got != "wlx-merge" {
		t.Fatalf("merged sync_file name = %q, want %q", got, "wlx-merge")
	}
}
