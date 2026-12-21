//go:build linux

package seat_test

import (
	"encoding/binary"
	"testing"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wp"
	"ekesti.dev/wlx/seat"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
)

func TestSeatHotplugPointerAxisAndKeymap(t *testing.T) {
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

	var (
		gotFrames []seat.AxisFrame
		gotKeymap []byte
		gotKeys   []uint32
	)
	mgr := seat.New(conn, seat.Handler{
		PointerAxis: func(f seat.AxisFrame) {
			gotFrames = append(gotFrames, f)
		},
		KeyboardKeymap: func(b []byte) {
			// Retain slice directly without copying to verify it outlives callback.
			gotKeymap = b
		},
		KeyboardEnter: func(_ uint32, _ core.Surface, keys []uint32) {
			gotKeys = append([]uint32(nil), keys...)
		},
	})

	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}
	compObj, err := reg.Bind(99, &core.CompositorInterface, 4)
	if err != nil {
		t.Fatalf("Bind compositor: %v", err)
	}
	surf, err := core.CompositorFromObject(compObj).CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface: %v", err)
	}
	if !mgr.HandleGlobal(reg, 1, core.SeatInterface.Name, 8) {
		t.Fatal("HandleGlobal did not claim wl_seat")
	}
	seatID := mgr.Seat().ID()

	// Server sends wl_seat.capabilities(POINTER | KEYBOARD).
	var msg []byte
	msg = binary.LittleEndian.AppendUint32(msg, seatID)
	msg = binary.LittleEndian.AppendUint32(msg, 12<<16) // capabilities opcode 0
	msg = binary.LittleEndian.AppendUint32(msg, core.SeatCapabilityPointer|core.SeatCapabilityKeyboard)
	if _, err := unix.Write(fds[1], msg); err != nil {
		t.Fatalf("write caps: %v", err)
	}
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if !mgr.HasPointer() || !mgr.HasKeyboard() {
		t.Fatalf("expected pointer and keyboard bound: ptr=%v kbd=%v", mgr.HasPointer(), mgr.HasKeyboard())
	}

	// Pointer object ID is seatID+1, keyboard object ID is seatID+2.
	ptrID := seatID + 1
	kbdID := seatID + 2

	// Send axis_source(finger) + axis(vertical, 12.5) + axis_value120(vertical, 120) + frame.
	msg = msg[:0]
	msg = binary.LittleEndian.AppendUint32(msg, ptrID)
	msg = binary.LittleEndian.AppendUint32(msg, (12<<16)|6) // axis_source
	msg = binary.LittleEndian.AppendUint32(msg, core.PointerAxisSourceFinger)
	msg = binary.LittleEndian.AppendUint32(msg, ptrID)
	msg = binary.LittleEndian.AppendUint32(msg, (20<<16)|4) // axis
	msg = binary.LittleEndian.AppendUint32(msg, 100)
	msg = binary.LittleEndian.AppendUint32(msg, core.PointerAxisVerticalScroll)
	msg = binary.LittleEndian.AppendUint32(msg, uint32(wlx.FixedFromFloat64(12.5)))
	msg = binary.LittleEndian.AppendUint32(msg, ptrID)
	msg = binary.LittleEndian.AppendUint32(msg, (16<<16)|9) // axis_value120
	msg = binary.LittleEndian.AppendUint32(msg, core.PointerAxisVerticalScroll)
	msg = binary.LittleEndian.AppendUint32(msg, 120)
	msg = binary.LittleEndian.AppendUint32(msg, ptrID)
	msg = binary.LittleEndian.AppendUint32(msg, (8<<16)|5) // frame
	// Also send a high-res value120-only frame without legacy axis event.
	msg = binary.LittleEndian.AppendUint32(msg, ptrID)
	msg = binary.LittleEndian.AppendUint32(msg, (16<<16)|9) // axis_value120
	msg = binary.LittleEndian.AppendUint32(msg, core.PointerAxisVerticalScroll)
	msg = binary.LittleEndian.AppendUint32(msg, 60)
	msg = binary.LittleEndian.AppendUint32(msg, ptrID)
	msg = binary.LittleEndian.AppendUint32(msg, (8<<16)|5) // frame
	if _, err := unix.Write(fds[1], msg); err != nil {
		t.Fatalf("write axis frame: %v", err)
	}

	// Send keyboard.keymap(xkb_v1, memfd, len) + keyboard.enter(serial, 0, [42, 30]).
	kmFD, err := unix.MemfdCreate("test-km", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("MemfdCreate: %v", err)
	}
	defer unix.Close(kmFD)
	kmPayload := []byte("xkb_keymap{}")
	_, _ = unix.Write(kmFD, kmPayload)

	var kmMsg []byte
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, kbdID)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, 16<<16) // keymap opcode 0
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, core.KeyboardKeymapFormatXkbV1)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, uint32(len(kmPayload)))
	// enter opcode 1: serial(u) + surface(o=surf.ID()) + keys(a: len=8, [42, 30])
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, kbdID)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, (28<<16)|1)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, 7)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, surf.ID())
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, 8)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, 42)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, 30)
	if _, err := unix.SendmsgN(fds[1], kmMsg, unix.UnixRights(kmFD), nil, unix.MSG_NOSIGNAL); err != nil {
		t.Fatalf("sendmsg keymap: %v", err)
	}

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents 2: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending 2: %v", err)
	}

	if len(gotFrames) != 2 || !gotFrames[0].IsPrecise() || gotFrames[0].DY != 12.5 || gotFrames[0].Value120Y != 120 {
		t.Fatalf("gotFrames = %+v, want 2 frames starting with DY=12.5 Value120Y=120", gotFrames)
	}
	if !gotFrames[1].HasAxis || gotFrames[1].Value120Y != 60 {
		t.Fatalf("value120-only frame = %+v, want HasAxis=true Value120Y=60", gotFrames[1])
	}
	if string(gotKeymap) != string(kmPayload) {
		t.Fatalf("gotKeymap = %q, want %q", gotKeymap, kmPayload)
	}
	if len(gotKeys) != 2 || gotKeys[0] != 42 || gotKeys[1] != 30 {
		t.Fatalf("gotKeys = %v, want [42 30]", gotKeys)
	}
}

func TestSeatAndCursorShapeGlobalRemoveAndRebind(t *testing.T) {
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

	var onSeatIDs []uint32
	removedCount := 0
	mgr := seat.New(conn, seat.Handler{
		OnSeat: func(s core.Seat) {
			onSeatIDs = append(onSeatIDs, s.ID())
		},
		OnSeatRemoved: func() {
			removedCount++
		},
	})

	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}

	if !mgr.HandleGlobal(reg, 10, core.SeatInterface.Name, 8) {
		t.Fatal("wl_seat 10 not claimed")
	}
	if !mgr.HandleGlobal(reg, 20, wp.CursorShapeManagerV1Interface.Name, 1) {
		t.Fatal("cursor_shape_mgr 20 not claimed")
	}
	firstSeatID := mgr.Seat().ID()

	// Grant pointer capability so cursorShapeDev is created.
	var msg []byte
	msg = binary.LittleEndian.AppendUint32(msg, firstSeatID)
	msg = binary.LittleEndian.AppendUint32(msg, 12<<16)
	msg = binary.LittleEndian.AppendUint32(msg, core.SeatCapabilityPointer)
	_, _ = unix.Write(fds[1], msg)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	if !mgr.HasPointer() || !mgr.HasCursorShape() {
		t.Fatalf("expected pointer and cursor shape bound")
	}

	// Remove cursor shape manager and verify clean rebind.
	mgr.HandleGlobalRemove(20)
	if mgr.HasCursorShape() {
		t.Fatal("HasCursorShape() = true after HandleGlobalRemove(20)")
	}
	if !mgr.HandleGlobal(reg, 21, wp.CursorShapeManagerV1Interface.Name, 1) {
		t.Fatal("replacement cursor_shape_mgr 21 not claimed")
	}
	if !mgr.HasCursorShape() {
		t.Fatal("HasCursorShape() = false after rebind")
	}

	// Remove seat 10 -> OnSeatRemoved fires, pointer/seat retired, new seat 11 binds cleanly.
	mgr.HandleGlobalRemove(10)
	if removedCount != 1 {
		t.Fatalf("removedCount = %d, want 1", removedCount)
	}
	if !mgr.Seat().IsZero() || mgr.HasPointer() || mgr.Capabilities() != 0 {
		t.Fatalf("seat not retired: seat=%d ptr=%v caps=%d", mgr.Seat().ID(), mgr.HasPointer(), mgr.Capabilities())
	}
	if !mgr.HandleGlobal(reg, 11, core.SeatInterface.Name, 8) {
		t.Fatal("replacement wl_seat 11 not claimed")
	}
	if mgr.Seat().IsZero() || mgr.Seat().ID() == firstSeatID {
		t.Fatalf("replacement seat did not bind: id=%d old=%d", mgr.Seat().ID(), firstSeatID)
	}
	if len(onSeatIDs) != 2 || onSeatIDs[0] != firstSeatID || onSeatIDs[1] != mgr.Seat().ID() {
		t.Fatalf("onSeatIDs = %v", onSeatIDs)
	}
}

func TestSetCursorSurfaceAndKeymapSafety(t *testing.T) {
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

	var keymapEvents [][]byte
	mgr := seat.New(conn, seat.Handler{
		KeyboardKeymap: func(b []byte) {
			if b == nil {
				keymapEvents = append(keymapEvents, nil)
			} else {
				keymapEvents = append(keymapEvents, append([]byte(nil), b...))
			}
		},
	})

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	compObj, _ := reg.Bind(1, &core.CompositorInterface, 4)
	surf, _ := core.CompositorFromObject(compObj).CreateSurface()
	mgr.HandleGlobal(reg, 2, core.SeatInterface.Name, 8)
	seatID := mgr.Seat().ID()

	var capsMsg []byte
	capsMsg = binary.LittleEndian.AppendUint32(capsMsg, seatID)
	capsMsg = binary.LittleEndian.AppendUint32(capsMsg, 12<<16)
	capsMsg = binary.LittleEndian.AppendUint32(capsMsg, core.SeatCapabilityPointer|core.SeatCapabilityKeyboard)
	_, _ = unix.Write(fds[1], capsMsg)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()

	ptrID := seatID + 1
	kbdID := seatID + 2

	// Drain wire before testing SetCursorSurface.
	_ = conn.Flush()
	_ = unix.SetNonblock(fds[1], true)
	var drain [4096]byte
	for {
		if _, err := unix.Read(fds[1], drain[:]); err != nil {
			break
		}
	}

	// Verify SetCursorSurface sends wl_pointer.set_cursor with surface ID and hotspot.
	if err := mgr.SetCursorSurface(99, surf, 4, 8); err != nil {
		t.Fatalf("SetCursorSurface: %v", err)
	}
	_ = conn.Flush()
	n, err := unix.Read(fds[1], drain[:])
	if err != nil || n < 24 {
		t.Fatalf("read set_cursor wire: n=%d err=%v", n, err)
	}
	gotObj := binary.LittleEndian.Uint32(drain[0:4])
	gotOp := binary.LittleEndian.Uint32(drain[4:8]) & 0xffff
	gotSerial := binary.LittleEndian.Uint32(drain[8:12])
	gotSurf := binary.LittleEndian.Uint32(drain[12:16])
	gotHotX := int32(binary.LittleEndian.Uint32(drain[16:20]))
	gotHotY := int32(binary.LittleEndian.Uint32(drain[20:24]))
	if gotObj != ptrID || gotOp != 0 || gotSerial != 99 || gotSurf != surf.ID() || gotHotX != 4 || gotHotY != 8 {
		t.Fatalf("set_cursor wire = obj=%d op=%d serial=%d surf=%d hot=(%d,%d)", gotObj, gotOp, gotSerial, gotSurf, gotHotX, gotHotY)
	}

	_ = unix.SetNonblock(fds[1], false)
	sendKeymap := func(format uint32, payload []byte, declaredSize uint32) {
		kmFD, err := unix.MemfdCreate("km-test", unix.MFD_CLOEXEC)
		if err != nil {
			t.Fatalf("MemfdCreate: %v", err)
		}
		defer unix.Close(kmFD)
		if len(payload) > 0 {
			_, _ = unix.Write(kmFD, payload)
		}
		var m []byte
		m = binary.LittleEndian.AppendUint32(m, kbdID)
		m = binary.LittleEndian.AppendUint32(m, 16<<16)
		m = binary.LittleEndian.AppendUint32(m, format)
		m = binary.LittleEndian.AppendUint32(m, declaredSize)
		if _, err := unix.SendmsgN(fds[1], m, unix.UnixRights(kmFD), nil, unix.MSG_NOSIGNAL); err != nil {
			t.Fatalf("SendmsgN: %v", err)
		}
		_ = conn.ReadEvents()
		_ = conn.DispatchPending()
	}

	// 1. Valid keymap.
	sendKeymap(core.KeyboardKeymapFormatXkbV1, []byte("xkb_keymap{}"), 12)
	// 2. NO_KEYMAP must invoke KeyboardKeymap(nil).
	sendKeymap(core.KeyboardKeymapFormatNoKeymap, nil, 0)
	// 3. Truncated/short backing FD (declared 4096, actual 5) must NOT SIGBUS and must invoke KeyboardKeymap(nil).
	sendKeymap(core.KeyboardKeymapFormatXkbV1, []byte("short"), 4096)
	// 4. Oversized declared size (> 16 MiB) must be rejected and invoke KeyboardKeymap(nil).
	sendKeymap(core.KeyboardKeymapFormatXkbV1, []byte("tiny"), 17<<20)

	if len(keymapEvents) != 4 {
		t.Fatalf("len(keymapEvents) = %d, want 4", len(keymapEvents))
	}
	if string(keymapEvents[0]) != "xkb_keymap{}" {
		t.Fatalf("keymapEvents[0] = %q", keymapEvents[0])
	}
	for i := 1; i < 4; i++ {
		if keymapEvents[i] != nil {
			t.Fatalf("keymapEvents[%d] = %q, want nil", i, keymapEvents[i])
		}
	}
}
