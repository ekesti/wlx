//go:build linux

package ime_test

import (
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ekesti/wlx/ime"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/zwp"
	"github.com/ekesti/wlx/wire"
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
