//go:build linux

package ime_test

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/ime"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/zwp"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
)

func TestClampSurroundingTextUTF8AndSelectionSafe(t *testing.T) {
	// 2000 CJK runes = 6000 UTF-8 bytes (> 4000-byte protocol limit).
	long := strings.Repeat("你", 2000)
	got, cur, anc, ok := ime.ClampSurroundingText(long, 3000, 3003)
	if !ok || len(got) > ime.MaxSurroundingBytes {
		t.Fatalf("clamped ok=%v len=%d, want true and <= %d", ok, len(got), ime.MaxSurroundingBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatal("clamped surrounding text split a UTF-8 rune")
	}
	if cur < 0 || cur > len(got) || anc < 0 || anc > len(got) || anc-cur != 3 {
		t.Fatalf("adjusted offsets = (cur=%d, anc=%d) for len=%d", cur, anc, len(got))
	}

	// Wide selection fitting within 4000 bytes (cursor 3000, anchor 5500 in 6000 ASCII bytes)
	// must keep the full 2500-byte selection intact without truncating anchor.
	ascii := strings.Repeat("a", 6000)
	got2, c2, a2, ok2 := ime.ClampSurroundingText(ascii, 3000, 5500)
	if !ok2 || len(got2) > ime.MaxSurroundingBytes || a2-c2 != 2500 {
		t.Fatalf("wide selection clamp = (ok=%v len=%d cur=%d anc=%d), want full 2500-byte span", ok2, len(got2), c2, a2)
	}

	// Selection exceeding 4000 bytes must report ok=false so set_surrounding_text is omitted.
	if _, _, _, ok3 := ime.ClampSurroundingText(ascii, 500, 5000); ok3 {
		t.Fatal("selection > 4000 bytes unexpectedly returned ok=true")
	}

	short, sc, sa, ok4 := ime.ClampSurroundingText("你好世界", 6, 6)
	if !ok4 || short != "你好世界" || sc != 6 || sa != 6 {
		t.Fatalf("short clamp = (%q, %d, %d, %v)", short, sc, sa, ok4)
	}
}

func TestDoneSerialMismatchHoldsDeferredSync(t *testing.T) {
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

	var client *ime.Client
	doneCount := 0
	client = ime.New(conn, ime.Handler{
		Done: func(_ ime.Event) {
			doneCount++
			client.Sync(ime.State{Enabled: true, HasSurrounding: true, Surrounding: "updated", ChangeCause: zwp.TextInputV3ChangeCauseOther})
		},
	})
	defer client.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)
	if !client.HandleGlobal(reg, 2, zwp.TextInputManagerV3Interface.Name, 1) {
		t.Fatal("HandleGlobal did not claim text_input_manager_v3")
	}
	client.BindSeat(core.SeatFromObject(seatObj))
	// Initial Sync sends commit #1.
	client.Sync(ime.State{Enabled: true, HasSurrounding: true, Surrounding: "init"})
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	// Drain client wire bytes sent so far.
	drain := make([]byte, 4096)
	_ = unix.SetNonblock(fds[1], true)
	for {
		if _, err := unix.Read(fds[1], drain); err != nil {
			break
		}
	}

	// Find zwp_text_input_v3 object ID: display=1, reg=2, seat=3, mgr=4, ti=5.
	const tiID = 5
	// Send stale done(serial=0): Done callback runs, but deferred Sync must NOT commit yet!
	var ev []byte
	ev = binary.LittleEndian.AppendUint32(ev, tiID)
	ev = binary.LittleEndian.AppendUint32(ev, (12<<16)|5) // done opcode 5
	ev = binary.LittleEndian.AppendUint32(ev, 0)          // stale serial 0 != commitSerial 1
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	if doneCount != 1 {
		t.Fatalf("doneCount = %d, want 1", doneCount)
	}
	if n, err := unix.Read(fds[1], drain); err == nil && n > 0 {
		t.Fatalf("stale done(0) prematurely committed %d bytes", n)
	}

	// Send matching done(serial=1): deferred Sync must now commit!
	ev = ev[:0]
	ev = binary.LittleEndian.AppendUint32(ev, tiID)
	ev = binary.LittleEndian.AppendUint32(ev, (12<<16)|5)
	ev = binary.LittleEndian.AppendUint32(ev, 1)
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	if n, err := unix.Read(fds[1], drain); err != nil || n == 0 {
		t.Fatalf("matching done(1) did not flush deferred Sync: n=%d err=%v", n, err)
	}
}

func drainOps(fd int) [][2]uint32 {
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
	var ops [][2]uint32
	for len(raw) >= 8 {
		objID := binary.LittleEndian.Uint32(raw[0:4])
		word := binary.LittleEndian.Uint32(raw[4:8])
		op := word & 0xffff
		sz := int(word >> 16)
		if sz < 8 || len(raw) < sz {
			break
		}
		ops = append(ops, [2]uint32{objID, op})
		raw = raw[sz:]
	}
	return ops
}

func TestIMEGlobalRemoveSeatReplacementAndSyncErrors(t *testing.T) {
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

	client := ime.New(conn, ime.Handler{})
	defer client.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seat1Obj, _ := reg.Bind(1, &core.SeatInterface, 1)
	seat2Obj, _ := reg.Bind(2, &core.SeatInterface, 1)

	if !client.HandleGlobal(reg, 10, zwp.TextInputManagerV3Interface.Name, 1) {
		t.Fatal("HandleGlobal did not claim text_input_manager_v3")
	}
	if !client.Available() {
		t.Fatal("Available() = false after bind")
	}
	client.BindSeat(core.SeatFromObject(seat1Obj))
	_ = conn.Flush()
	_ = drainOps(fds[1])

	// 1. Valid SyncErr succeeds and caches surrounding text.
	if err := client.SyncErr(ime.State{Enabled: true, HasSurrounding: true, Surrounding: "hello", CursorByte: 5, AnchorByte: 5}); err != nil {
		t.Fatalf("initial valid SyncErr: %v", err)
	}
	_ = conn.Flush()
	_ = drainOps(fds[1])

	// 2. Embedded NUL in surrounding text must fail SyncErr, re-send enable (opcode 1)
	// to clear stale compositor surrounding text, and NOT suppress subsequent retries.
	if err := client.SyncErr(ime.State{Enabled: true, HasSurrounding: true, Surrounding: "a\x00b", CursorByte: 1, AnchorByte: 1}); err == nil {
		t.Fatal("SyncErr with embedded NUL unexpectedly succeeded")
	}
	_ = conn.Flush()
	ops := drainOps(fds[1])
	sawEnable := false
	sawSurrounding := false
	sawCommit := false
	for _, op := range ops {
		switch op[1] {
		case 1: // enable
			sawEnable = true
		case 3: // set_surrounding_text
			sawSurrounding = true
		case 7: // commit
			sawCommit = true
		}
	}
	if !sawEnable || sawSurrounding || !sawCommit {
		t.Fatalf("embedded NUL sync ops = %v, want enable=true surrounding=false commit=true", ops)
	}

	// 3. Subsequent valid SyncErr must send set_surrounding_text cleanly.
	if err := client.SyncErr(ime.State{Enabled: true, HasSurrounding: true, Surrounding: "fixed", CursorByte: 5, AnchorByte: 5}); err != nil {
		t.Fatalf("recovery SyncErr: %v", err)
	}
	_ = conn.Flush()
	ops = drainOps(fds[1])
	sawSurrounding = false
	for _, op := range ops {
		if op[1] == 3 {
			sawSurrounding = true
		}
	}
	if !sawSurrounding {
		t.Fatalf("recovery SyncErr did not send set_surrounding_text: ops=%v", ops)
	}

	// 4. Seat replacement retires old text_input and creates a new one.
	client.BindSeat(core.SeatFromObject(seat2Obj))
	_ = conn.Flush()
	ops = drainOps(fds[1])
	sawDestroy := false
	sawGetTI := false
	for _, op := range ops {
		if op[1] == 0 { // text_input_v3.destroy or mgr.destroy
			sawDestroy = true
		}
		if op[1] == 1 { // mgr.get_text_input
			sawGetTI = true
		}
	}
	if !sawDestroy || !sawGetTI {
		t.Fatalf("BindSeat replacement ops = %v, want destroy and get_text_input", ops)
	}

	// 5. HandleGlobalRemove retires manager + text_input and allows clean rebind.
	client.HandleGlobalRemove(10)
	if client.Available() {
		t.Fatal("Available() = true after HandleGlobalRemove")
	}
	if !client.HandleGlobal(reg, 11, zwp.TextInputManagerV3Interface.Name, 1) {
		t.Fatal("rebind HandleGlobal did not claim replacement manager")
	}
	if !client.Available() {
		t.Fatal("Available() = false after rebind")
	}

	// 6. SyncErr after Close returns ErrDestroyed.
	client.Close()
	if err := client.SyncErr(ime.State{Enabled: true}); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("SyncErr after Close = %v, want ErrDestroyed", err)
	}
}

func TestDeferredSyncErrorSurfacedViaHandlerAndPreservesReset(t *testing.T) {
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

	var client *ime.Client
	var gotSyncErrs []error
	step := 0
	client = ime.New(conn, ime.Handler{
		Done: func(_ ime.Event) {
			step++
			switch step {
			case 1:
				// Two deferred syncs in one Done: first requests Reset=true, second
				// keeps Enabled=true with Reset=false and an unmarshallable NUL byte.
				// Reset must be preserved (so it flushes even on mismatched serial) and
				// the marshalling error must be surfaced to Handler.SyncError.
				_ = client.SyncErr(ime.State{Enabled: true, Reset: true})
				_ = client.SyncErr(ime.State{
					Enabled:        true,
					HasSurrounding: true,
					Surrounding:    "bad\x00nul",
					CursorByte:     3,
					AnchorByte:     3,
				})
			case 2:
				// Valid deferred sync on matching serial must NOT invoke SyncError.
				_ = client.SyncErr(ime.State{
					Enabled:        true,
					HasSurrounding: true,
					Surrounding:    "clean",
					CursorByte:     5,
					AnchorByte:     5,
				})
			}
		},
		SyncError: func(err error) {
			gotSyncErrs = append(gotSyncErrs, err)
		},
	})
	defer client.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)
	if !client.HandleGlobal(reg, 2, zwp.TextInputManagerV3Interface.Name, 1) {
		t.Fatal("HandleGlobal did not claim text_input_manager_v3")
	}
	client.BindSeat(core.SeatFromObject(seatObj))
	if err := client.SyncErr(ime.State{Enabled: true, HasSurrounding: true, Surrounding: "init", CursorByte: 4, AnchorByte: 4}); err != nil {
		t.Fatalf("initial SyncErr: %v", err)
	}
	_ = conn.Flush()
	_ = drainOps(fds[1])

	const tiID = 5
	sendDone := func(serial uint32) {
		var ev []byte
		ev = binary.LittleEndian.AppendUint32(ev, tiID)
		ev = binary.LittleEndian.AppendUint32(ev, (12<<16)|5) // done opcode 5
		ev = binary.LittleEndian.AppendUint32(ev, serial)
		if _, err := unix.Write(fds[1], ev); err != nil {
			t.Fatalf("write done(%d): %v", serial, err)
		}
		if err := conn.ReadEvents(); err != nil {
			t.Fatalf("ReadEvents: %v", err)
		}
		if err := conn.DispatchPending(); err != nil {
			t.Fatalf("DispatchPending: %v", err)
		}
	}

	// Step 1: mismatched serial 0 != commitSerial 1, but preserved Reset=true forces
	// immediate flush -> embedded NUL fails SetSurroundingText -> SyncError receives it.
	sendDone(0)
	if len(gotSyncErrs) != 1 || gotSyncErrs[0] == nil {
		t.Fatalf("SyncError calls after step 1 = %v, want 1 non-nil error", gotSyncErrs)
	}
	_ = conn.Flush()
	_ = drainOps(fds[1])

	// Step 2: matching serial 2 (initial commit 1 + step 1 commit 2) -> valid deferred sync succeeds.
	sendDone(2)
	if len(gotSyncErrs) != 1 {
		t.Fatalf("SyncError calls after clean step 2 = %v, want still 1", gotSyncErrs)
	}
}
