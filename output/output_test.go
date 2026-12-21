//go:build linux

package output_test

import (
	"encoding/binary"
	"testing"

	"ekesti.dev/wlx/output"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/xdg"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
)

func TestOutputInfoGeometryScaleRotationAndInternal(t *testing.T) {
	info := &output.Info{
		NameID:     1,
		Connector:  "eDP-1",
		Label:      "Built-in",
		Width:      1920,
		Height:     1080,
		Transform:  1, // 90 deg CCW -> 270 deg CW; physical 1080x1920
		LogicalX:   0,
		LogicalY:   0,
		LogicalW:   720,
		LogicalH:   1280,
		HasLogical: true,
		Scale:      2,
	}
	if rot := info.RotationDegrees(); rot != 270 {
		t.Fatalf("RotationDegrees(transform_90) = %d, want 270", rot)
	}
	if rot := (&output.Info{Transform: 3}).RotationDegrees(); rot != 90 {
		t.Fatalf("RotationDegrees(transform_270) = %d, want 90", rot)
	}
	if !info.IsInternal() {
		t.Fatal("eDP-1 should be internal")
	}
	if sf := info.ScaleFactor(); sf != 1.5 {
		t.Fatalf("ScaleFactor = %v, want 1.5", sf)
	}
	x, y, w, h := info.LogicalBounds()
	if x != 0 || y != 0 || w != 720 || h != 1280 {
		t.Fatalf("LogicalBounds = (%d,%d,%d,%d), want (0,0,720,1280)", x, y, w, h)
	}

	// Fallback without zxdg_output_v1 uses physical dimensions / integer scale.
	fallback := &output.Info{
		Connector: "DP-2",
		X:         1646,
		Y:         0,
		Width:     3840,
		Height:    2160,
		Scale:     2,
	}
	if fallback.IsInternal() {
		t.Fatal("DP-2 should not be internal")
	}
	x, y, w, h = fallback.LogicalBounds()
	if x != 1646 || y != 0 || w != 1920 || h != 1080 {
		t.Fatalf("fallback LogicalBounds = (%d,%d,%d,%d), want (1646,0,1920,1080)", x, y, w, h)
	}
	if sf := fallback.ScaleFactor(); sf != 2 {
		t.Fatalf("fallback ScaleFactor = %v, want 2", sf)
	}
}

func readWireMsgs(fd int) [][2]uint32 {
	_ = unix.SetNonblock(fd, true)
	var raw []byte
	var tmp [4096]byte
	for {
		n, err := unix.Read(fd, tmp[:])
		if n > 0 {
			raw = append(raw, tmp[:n]...)
		}
		if err != nil || n == 0 {
			break
		}
	}
	var out [][2]uint32
	for len(raw) >= 8 {
		objID := binary.LittleEndian.Uint32(raw[0:4])
		word := binary.LittleEndian.Uint32(raw[4:8])
		op := word & 0xffff
		sz := int(word >> 16)
		if sz < 8 || len(raw) < sz {
			break
		}
		out = append(out, [2]uint32{objID, op})
		raw = raw[sz:]
	}
	return out
}

func appendWlMsg(dst []byte, objID uint32, opcode uint16, payload []byte) []byte {
	size := uint32(8 + len(payload))
	dst = binary.LittleEndian.AppendUint32(dst, objID)
	dst = binary.LittleEndian.AppendUint32(dst, (size<<16)|uint32(opcode))
	return append(dst, payload...)
}

func appendWlString(dst []byte, s string) []byte {
	n := uint32(len(s) + 1)
	dst = binary.LittleEndian.AppendUint32(dst, n)
	dst = append(dst, s...)
	dst = append(dst, 0)
	for len(dst)%4 != 0 {
		dst = append(dst, 0)
	}
	return dst
}

func TestOutputXdgManagerDuplicateGuardAndRebind(t *testing.T) {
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

	mgr := output.New(conn, output.Handler{})
	defer mgr.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}
	_ = conn.Flush()
	_ = readWireMsgs(fds[1])

	// First zxdg_output_manager_v1 binds; duplicate advertisement must be ignored without leaking.
	if !mgr.HandleGlobal(reg, 10, xdg.OutputManagerV1Interface.Name, 3) {
		t.Fatal("first zxdg_output_manager_v1 not claimed")
	}
	if !mgr.HandleGlobal(reg, 11, xdg.OutputManagerV1Interface.Name, 3) {
		t.Fatal("duplicate zxdg_output_manager_v1 not claimed")
	}
	_ = conn.Flush()
	msgs := readWireMsgs(fds[1])
	bindCount := 0
	for _, m := range msgs {
		if m[0] == reg.ID() && m[1] == 0 {
			bindCount++
		}
	}
	if bindCount != 1 {
		t.Fatalf("registry.bind count = %d, want 1 (duplicate advertisement must not rebind)", bindCount)
	}

	// Remove name 10 -> manager destroyed; name 12 can now bind and attach to new output.
	mgr.HandleGlobalRemove(10)
	if !mgr.HandleGlobal(reg, 12, xdg.OutputManagerV1Interface.Name, 3) {
		t.Fatal("replacement zxdg_output_manager_v1 not claimed")
	}
	if !mgr.HandleGlobal(reg, 20, core.OutputInterface.Name, 4) {
		t.Fatal("wl_output not claimed")
	}
	_ = conn.Flush()
	msgs = readWireMsgs(fds[1])
	destroyedOld := false
	boundNew := 0
	for _, m := range msgs {
		if m[0] == 3 && m[1] == 0 { // zxdg_output_manager_v1.destroy on ID 3
			destroyedOld = true
		}
		if m[0] == reg.ID() && m[1] == 0 {
			boundNew++
		}
	}
	if !destroyedOld {
		t.Fatal("old zxdg_output_manager_v1 was not destroyed on HandleGlobalRemove")
	}
	if boundNew != 2 {
		t.Fatalf("expected 2 binds (replacement xdg_output_manager + wl_output), got %d", boundNew)
	}
	list := mgr.List()
	if len(list) != 1 || list[0].XdgOutput.IsZero() {
		t.Fatalf("new output did not attach replacement zxdg_output_v1: %+v", list)
	}
}

func TestOutputV1SyncCompletionAndSubsequentUpdates(t *testing.T) {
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

	var dones []output.Info
	mgr := output.New(conn, output.Handler{
		OnDone: func(info *output.Info) {
			dones = append(dones, *info)
		},
	})
	defer mgr.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}
	_ = conn.Flush()
	_ = readWireMsgs(fds[1])

	// Bind legacy wl_output v1 without zxdg_output_manager_v1.
	if !mgr.HandleGlobal(reg, 5, core.OutputInterface.Name, 1) {
		t.Fatal("wl_output v1 not claimed")
	}
	_ = conn.Flush()

	// Expect reg.bind -> outID=3, followed by wl_display.sync -> cbID=4.
	outList := mgr.List()
	if len(outList) != 1 || outList[0].Output.Version() != 1 {
		t.Fatalf("unexpected v1 output list: %+v", outList)
	}
	outID := outList[0].Output.ID()
	msgs := readWireMsgs(fds[1])
	sawSync := false
	for _, m := range msgs {
		if m[0] == 1 && m[1] == 0 {
			sawSync = true
		}
	}
	if !sawSync {
		t.Fatalf("expected wl_display.sync after binding wl_output v1, msgs=%v", msgs)
	}
	cbID := outID + 1

	// Deliver initial geometry + mode BEFORE sync callback done: OnDone must wait for sync.
	var geom []byte
	geom = binary.LittleEndian.AppendUint32(geom, 100) // x
	geom = binary.LittleEndian.AppendUint32(geom, 200) // y
	geom = binary.LittleEndian.AppendUint32(geom, 500) // phys_w
	geom = binary.LittleEndian.AppendUint32(geom, 300) // phys_h
	geom = binary.LittleEndian.AppendUint32(geom, 0)   // subpixel
	geom = appendWlString(geom, "Vendor")
	geom = appendWlString(geom, "LegacyMonitor")
	geom = binary.LittleEndian.AppendUint32(geom, 0) // transform

	var mode []byte
	mode = binary.LittleEndian.AppendUint32(mode, core.OutputModeCurrent)
	mode = binary.LittleEndian.AppendUint32(mode, 1920)
	mode = binary.LittleEndian.AppendUint32(mode, 1080)
	mode = binary.LittleEndian.AppendUint32(mode, 60000)

	var ev []byte
	ev = appendWlMsg(ev, outID, 0, geom)
	ev = appendWlMsg(ev, outID, 1, mode)
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	if len(dones) != 0 {
		t.Fatalf("OnDone fired prematurely before v1 sync: %+v", dones)
	}

	// Now deliver wl_callback.done for the v1 sync callback.
	var cbDone []byte
	cbDone = binary.LittleEndian.AppendUint32(cbDone, 1)
	_, _ = unix.Write(fds[1], appendWlMsg(nil, cbID, 0, cbDone))
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	if len(dones) != 1 || dones[0].Width != 1920 || dones[0].Height != 1080 || dones[0].X != 100 || dones[0].RefreshHz != 60 {
		t.Fatalf("initial v1 OnDone = %+v", dones)
	}

	// Subsequent current Mode update on initialized v1 output must also fire OnDone.
	var mode2 []byte
	mode2 = binary.LittleEndian.AppendUint32(mode2, core.OutputModeCurrent)
	mode2 = binary.LittleEndian.AppendUint32(mode2, 2560)
	mode2 = binary.LittleEndian.AppendUint32(mode2, 1440)
	mode2 = binary.LittleEndian.AppendUint32(mode2, 144000)
	_, _ = unix.Write(fds[1], appendWlMsg(nil, outID, 1, mode2))
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	if len(dones) != 2 || dones[1].Width != 2560 || dones[1].RefreshHz != 144 {
		t.Fatalf("subsequent v1 OnDone = %+v", dones)
	}
}

func TestOutputV1WithXdgOutputV3CompletesViaSync(t *testing.T) {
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

	var dones []output.Info
	mgr := output.New(conn, output.Handler{
		OnDone: func(info *output.Info) {
			dones = append(dones, *info)
		},
	})
	defer mgr.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	// Bind zxdg_output_manager_v1 v3 (which omits xdg_output.done), then wl_output v1 (which omits wl_output.done).
	mgr.HandleGlobal(reg, 1, xdg.OutputManagerV1Interface.Name, 3) // ID 3
	mgr.HandleGlobal(reg, 2, core.OutputInterface.Name, 1)         // outID 4, xdgOutID 5, syncCB 6
	_ = conn.Flush()
	_ = readWireMsgs(fds[1])

	const (
		outID    = 4
		xdgOutID = 5
		cbID     = 6
	)
	var mode []byte
	mode = binary.LittleEndian.AppendUint32(mode, core.OutputModeCurrent)
	mode = binary.LittleEndian.AppendUint32(mode, 3840)
	mode = binary.LittleEndian.AppendUint32(mode, 2160)
	mode = binary.LittleEndian.AppendUint32(mode, 60000)

	var lpos, lsize, cbDone []byte
	lpos = binary.LittleEndian.AppendUint32(lpos, 0)
	lpos = binary.LittleEndian.AppendUint32(lpos, 0)
	lsize = binary.LittleEndian.AppendUint32(lsize, 2560)
	lsize = binary.LittleEndian.AppendUint32(lsize, 1440)
	cbDone = binary.LittleEndian.AppendUint32(cbDone, 1)

	var ev []byte
	ev = appendWlMsg(ev, outID, 1, mode)
	ev = appendWlMsg(ev, xdgOutID, 0, lpos)
	ev = appendWlMsg(ev, xdgOutID, 1, lsize)
	ev = appendWlMsg(ev, cbID, 0, cbDone)
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()

	if len(dones) != 1 || !dones[0].HasLogical || dones[0].LogicalW != 2560 || dones[0].ScaleFactor() != 1.5 {
		t.Fatalf("v1 + xdg_output v3 OnDone = %+v", dones)
	}
}
