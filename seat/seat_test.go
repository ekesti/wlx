//go:build linux

package seat_test

import (
	"encoding/binary"
	"testing"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/seat"
	"github.com/ekesti/wlx/wire"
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
	// enter opcode 1: serial(u) + surface(o=0) + keys(a: len=8, [42, 30])
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, kbdID)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, (28<<16)|1)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, 7)
	kmMsg = binary.LittleEndian.AppendUint32(kmMsg, 0)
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
