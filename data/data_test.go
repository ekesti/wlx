//go:build linux

package data_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"ekesti.dev/wlx/data"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wlr"
	"ekesti.dev/wlx/proto/wp"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
)

func TestSetSelectionLargePayloadInvalidMIMEAndExtPreference(t *testing.T) {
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

	dev := data.New(conn, data.Handler{})
	defer dev.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)

	// Advertise zwlr_data_control_manager_v1 BEFORE ext_data_control_manager_v1:
	// ext must still win once seat is bound.
	if !dev.HandleGlobal(reg, 2, wlr.DataControlManagerV1Interface.Name, 2) {
		t.Fatal("wlr global not claimed")
	}
	if !dev.HandleGlobal(reg, 3, wp.DataControlManagerV1Interface.Name, 1) {
		t.Fatal("ext global not claimed")
	}
	dev.BindSeat(core.SeatFromObject(seatObj))
	if !dev.HasDataControl() {
		t.Fatal("HasDataControl() = false")
	}

	// Publish valid >64KB payload.
	want := bytes.Repeat([]byte("WLX-DATA-LARGE-PAYLOAD-"), 12000)
	if err := dev.SetSelection(map[string][]byte{"text/plain": want}, 0, nil); err != nil {
		t.Fatalf("SetSelection valid: %v", err)
	}
	if !dev.OwnsSelection() {
		t.Fatal("OwnsSelection = false after valid SetSelection")
	}

	// Invalid MIME containing NUL must fail and preserve existing selection ownership.
	if err := dev.SetSelection(map[string][]byte{"bad\x00mime": []byte("x")}, 0, nil); err == nil {
		t.Fatal("SetSelection with embedded NUL MIME unexpectedly succeeded")
	}
	if !dev.OwnsSelection() {
		t.Fatal("failed SetSelection clobbered previous ownership")
	}

	// Simulate compositor sending ext_data_control_source_v1.send("text/plain", pipeWriteFD)
	// over a blocking pipe to verify large (>64KB) transfer completes cleanly.
	// IDs: display=1, reg=2, seat=3, wlrMgr=4, extMgr=5, extDev=6, src=7.
	const srcID = 7
	var pipeFDs [2]int
	if err := unix.Pipe2(pipeFDs[:], unix.O_CLOEXEC); err != nil {
		t.Fatalf("Pipe2: %v", err)
	}
	defer unix.Close(pipeFDs[0])

	mime := "text/plain\x00"
	padded := (len(mime) + 3) &^ 3
	var msg []byte
	msg = binary.LittleEndian.AppendUint32(msg, srcID)
	msg = binary.LittleEndian.AppendUint32(msg, uint32((12+padded)<<16)) // send opcode 0
	msg = binary.LittleEndian.AppendUint32(msg, uint32(len(mime)))
	msg = append(msg, mime...)
	for len(msg)%4 != 0 {
		msg = append(msg, 0)
	}
	if _, err := unix.SendmsgN(fds[1], msg, unix.UnixRights(pipeFDs[1]), nil, unix.MSG_NOSIGNAL); err != nil {
		_ = unix.Close(pipeFDs[1])
		t.Fatalf("sendmsg: %v", err)
	}
	_ = unix.Close(pipeFDs[1])

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}

	rFile := &fdReader{fd: pipeFDs[0]}
	got, err := io.ReadAll(rFile)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("large clipboard transfer len=%d, want %d", len(got), len(want))
	}
}

type fdReader struct{ fd int }

func (r *fdReader) Read(p []byte) (int, error) {
	n, err := unix.Read(r.fd, p)
	if n == 0 && err == nil {
		return 0, io.EOF
	}
	return n, err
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

func readWireOps(fd int) [][2]uint32 {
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

func emitServerOffer(dst []byte, devID, offerID uint32, mime string, selOp uint16, emitSelection bool) []byte {
	var pNew, pMime, pSel []byte
	pNew = binary.LittleEndian.AppendUint32(pNew, offerID)
	dst = appendWlMsg(dst, devID, 0, pNew) // data_offer
	pMime = appendWlString(pMime, mime)
	dst = appendWlMsg(dst, offerID, 0, pMime) // offer(mime)
	if emitSelection {
		pSel = binary.LittleEndian.AppendUint32(pSel, offerID)
		dst = appendWlMsg(dst, devID, selOp, pSel)
	}
	return dst
}

func TestDataControlFinishedClearsSelectionAndAvoidsWlrLoop(t *testing.T) {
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

	var selEvents []*data.Offer
	dev := data.New(conn, data.Handler{
		OnSelection: func(o *data.Offer) {
			selEvents = append(selEvents, o)
		},
	})
	defer dev.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)                   // ID 3
	dev.HandleGlobal(reg, 2, wlr.DataControlManagerV1Interface.Name, 2) // ID 4
	dev.BindSeat(core.SeatFromObject(seatObj))                          // wlrDev ID 5
	_ = conn.Flush()
	_ = readWireOps(fds[1])

	const wlrMgrID = 4
	const wlrDevID = 5

	// Deliver wlr selection offer 0xff000001.
	var ev []byte
	ev = emitServerOffer(ev, wlrDevID, 0xff000001, "text/plain", 1, true)
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	if dev.Selection() == nil || dev.Selection().ID() != 0xff000001 {
		t.Fatalf("Selection() = %v, want 0xff000001", dev.Selection())
	}

	// Send zwlr_data_control_device_v1.finished (opcode 2) with NO extMgr present:
	// must clear selection, notify OnSelection(nil), destroy wlrDev, and NOT recreate wlrDev.
	_, _ = unix.Write(fds[1], appendWlMsg(nil, wlrDevID, 2, nil))
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	_ = conn.Flush()

	if dev.Selection() != nil {
		t.Fatalf("Selection() = %v after finished, want nil", dev.Selection())
	}
	if dev.HasDataControl() {
		t.Fatal("HasDataControl() = true after wlr finished without extMgr (would loop!)")
	}
	if len(selEvents) != 2 || selEvents[1] != nil {
		t.Fatalf("selEvents = %v, want [offer, nil]", selEvents)
	}
	ops := readWireOps(fds[1])
	for _, op := range ops {
		if op[0] == wlrMgrID && op[1] == 1 {
			t.Fatalf("unexpected wlrMgr.get_data_device after finished without extMgr: ops=%v", ops)
		}
	}
}

func TestInvalidateCoreSelectionAndOrphanCleanup(t *testing.T) {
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

	var selEvents []*data.Offer
	dev := data.New(conn, data.Handler{
		OnSelection: func(o *data.Offer) {
			selEvents = append(selEvents, o)
		},
	})

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)                 // ID 3
	dev.HandleGlobal(reg, 2, core.DataDeviceManagerInterface.Name, 3) // ID 4
	dev.BindSeat(core.SeatFromObject(seatObj))                        // dataDevice ID 5
	_ = conn.Flush()
	_ = readWireOps(fds[1])

	const dataDevID = 5

	// Send orphan offer 0xff000001 (never referenced), then selection offer 0xff000002.
	var ev []byte
	ev = emitServerOffer(ev, dataDevID, 0xff000001, "text/plain", 5, false)
	ev = emitServerOffer(ev, dataDevID, 0xff000002, "text/plain", 5, true)
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	_ = conn.Flush()

	if dev.Selection() == nil || dev.Selection().ID() != 0xff000002 {
		t.Fatalf("Selection() = %v, want 0xff000002", dev.Selection())
	}
	ops := readWireOps(fds[1])
	destroyedOrphan := false
	for _, op := range ops {
		if op[0] == 0xff000001 && op[1] == 2 { // wl_data_offer.destroy opcode 2
			destroyedOrphan = true
		}
	}
	if !destroyedOrphan {
		t.Fatalf("orphan offer 0xff000001 was not destroyed on selection update: ops=%v", ops)
	}

	// InvalidateCoreSelection destroys expired core offer and notifies OnSelection(nil).
	dev.InvalidateCoreSelection()
	_ = conn.Flush()
	if dev.Selection() != nil {
		t.Fatalf("Selection() = %v after InvalidateCoreSelection, want nil", dev.Selection())
	}
	if len(selEvents) != 2 || selEvents[1] != nil {
		t.Fatalf("selEvents = %v, want [offer, nil]", selEvents)
	}
	ops = readWireOps(fds[1])
	destroyedSel := false
	for _, op := range ops {
		if op[0] == 0xff000002 && op[1] == 2 {
			destroyedSel = true
		}
	}
	if !destroyedSel {
		t.Fatalf("expired core selection offer was not destroyed: ops=%v", ops)
	}

	// Close() must destroy core dataDeviceMgr proxy cleanly (#51).
	dev.Close()
}

func TestDataGlobalRemoveAndSeatReplacement(t *testing.T) {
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

	cancelled := 0
	var selEvents []*data.Offer
	dev := data.New(conn, data.Handler{
		OnSelection: func(o *data.Offer) { selEvents = append(selEvents, o) },
	})
	defer dev.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seat1, _ := reg.Bind(1, &core.SeatInterface, 1) // 3
	seat2, _ := reg.Bind(2, &core.SeatInterface, 1) // 4
	dev.HandleGlobal(reg, 10, core.DataDeviceManagerInterface.Name, 3)
	dev.HandleGlobal(reg, 11, wp.DataControlManagerV1Interface.Name, 1)
	dev.BindSeat(core.SeatFromObject(seat1))
	if err := dev.SetSelection(map[string][]byte{"text/plain": []byte("abc")}, 0, func() { cancelled++ }); err != nil {
		t.Fatalf("SetSelection: %v", err)
	}

	// Remove ext manager global and rebind replacement.
	dev.HandleGlobalRemove(11)
	dev.HandleGlobal(reg, 12, wp.DataControlManagerV1Interface.Name, 1)

	// UnbindSeat retires seat devices + owned selection.
	dev.UnbindSeat()
	if dev.HasDataDevice() || dev.HasDataControl() || dev.OwnsSelection() || cancelled != 1 {
		t.Fatalf("UnbindSeat incomplete: core=%v dc=%v owns=%v cancelled=%d",
			dev.HasDataDevice(), dev.HasDataControl(), dev.OwnsSelection(), cancelled)
	}

	// Rebind replacement seat2.
	dev.BindSeat(core.SeatFromObject(seat2))
	if !dev.HasDataDevice() || !dev.HasDataControl() {
		t.Fatalf("BindSeat(seat2) failed: core=%v dc=%v", dev.HasDataDevice(), dev.HasDataControl())
	}
	_ = selEvents
}

func TestOfferReadLimitedSizeLimitAndFlushTimeout(t *testing.T) {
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

	dev := data.New(conn, data.Handler{})
	defer dev.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)                  // 3
	dev.HandleGlobal(reg, 2, wp.DataControlManagerV1Interface.Name, 1) // 4
	dev.BindSeat(core.SeatFromObject(seatObj))                         // extDev 5
	_ = conn.Flush()
	_ = readWireOps(fds[1])

	const extDevID = 5
	const offerID = 0xff000010
	ev := emitServerOffer(nil, extDevID, offerID, "text/plain", 1, true)
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	off := dev.Selection()
	if off == nil {
		t.Fatal("missing selection offer")
	}

	// Serve Receive requests from the server socket in a goroutine.
	serveOnce := func(payload []byte) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = unix.SetNonblock(fds[1], false)
			buf := make([]byte, 512)
			oob := make([]byte, unix.CmsgSpace(4))
			_, oobn, _, _, err := unix.Recvmsg(fds[1], buf, oob, 0)
			if err != nil {
				return
			}
			scms, err := unix.ParseSocketControlMessage(oob[:oobn])
			if err != nil || len(scms) == 0 {
				return
			}
			rfds, err := unix.ParseUnixRights(&scms[0])
			if err != nil || len(rfds) == 0 {
				return
			}
			wfd := rfds[0]
			if len(payload) > 0 {
				_, _ = unix.Write(wfd, payload)
			}
			_ = unix.Close(wfd)
		}()
		return done
	}

	// 1. Payload within limit succeeds.
	done := serveOnce([]byte("hello"))
	got, err := off.ReadLimited("text/plain", time.Second, 16)
	<-done
	if err != nil || string(got) != "hello" {
		t.Fatalf("ReadLimited valid = (%q, %v), want (\"hello\", nil)", got, err)
	}

	// 2. Payload exceeding maxBytes returns ErrOfferTooLarge.
	done = serveOnce(bytes.Repeat([]byte("X"), 32))
	_, err = off.ReadLimited("text/plain", time.Second, 16)
	<-done
	if !errors.Is(err, data.ErrOfferTooLarge) {
		t.Fatalf("ReadLimited oversized err = %v, want ErrOfferTooLarge", err)
	}

	// 3. Saturated Wayland socket (TryFlush hits EAGAIN) must respect timeout instead of blocking forever.
	_ = unix.SetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_SNDBUF, 4096)
	_ = unix.SetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_RCVBUF, 4096)
	hitEAGAIN := false
	for range 4000 {
		if _, err := disp.Sync(); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if err := conn.TryFlush(); errors.Is(err, unix.EAGAIN) {
			hitEAGAIN = true
			break
		}
	}
	if hitEAGAIN {
		start := time.Now()
		_, err = off.ReadLimited("text/plain", 60*time.Millisecond, 1024)
		elapsed := time.Since(start)
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("ReadLimited under saturated socket err = %v, want os.ErrDeadlineExceeded", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("ReadLimited under saturated socket blocked for %v", elapsed)
		}
	}
}

func TestServeFDClonesMIMEsAndBoundsConcurrentWorkers(t *testing.T) {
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

	dev := data.New(conn, data.Handler{})
	defer dev.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)                  // 3
	dev.HandleGlobal(reg, 2, wp.DataControlManagerV1Interface.Name, 1) // 4
	dev.BindSeat(core.SeatFromObject(seatObj))                         // extDev 5

	// Large payload so blocking pipes stall in writeAllFD and occupy worker slots.
	payload := bytes.Repeat([]byte("P"), 256<<10)
	mimes := map[string][]byte{"text/plain": payload}
	if err := dev.SetSelection(mimes, 0, nil); err != nil { // src ID 6
		t.Fatalf("SetSelection: %v", err)
	}
	// Mutate caller's map & backing slice immediately after SetSelection; must NOT race or alter served data.
	payload[0] = 'Z'
	mimes["text/plain"] = []byte("MUTATED")
	delete(mimes, "text/plain")

	const srcID = 6
	sendEvent := func(wfd int) {
		mime := "text/plain\x00"
		padded := (len(mime) + 3) &^ 3
		var msg []byte
		msg = binary.LittleEndian.AppendUint32(msg, srcID)
		msg = binary.LittleEndian.AppendUint32(msg, uint32((12+padded)<<16))
		msg = binary.LittleEndian.AppendUint32(msg, uint32(len(mime)))
		msg = append(msg, mime...)
		for len(msg)%4 != 0 {
			msg = append(msg, 0)
		}
		if _, err := unix.SendmsgN(fds[1], msg, unix.UnixRights(wfd), nil, unix.MSG_NOSIGNAL); err != nil {
			t.Fatalf("SendmsgN: %v", err)
		}
	}

	// Saturate all 32 concurrent workers with unread pipes.
	readEnds := make([]int, 0, 32)
	defer func() {
		for _, rfd := range readEnds {
			_ = unix.Close(rfd)
		}
	}()
	for range 32 {
		var p [2]int
		if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
			t.Fatalf("Pipe2: %v", err)
		}
		readEnds = append(readEnds, p[0])
		sendEvent(p[1])
		_ = unix.Close(p[1])
	}
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()

	// The 33rd send must be rejected immediately and its write FD closed -> immediate EOF on read end!
	var p33 [2]int
	if err := unix.Pipe2(p33[:], unix.O_CLOEXEC); err != nil {
		t.Fatalf("Pipe2 33: %v", err)
	}
	defer unix.Close(p33[0])
	sendEvent(p33[1])
	_ = unix.Close(p33[1])
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()

	var buf [16]byte
	n, err := unix.Read(p33[0], buf[:])
	if err != nil || n != 0 {
		t.Fatalf("33rd send expected immediate EOF (rejected at worker cap), got n=%d err=%v", n, err)
	}

	// Verify first worker delivers unmutated cloned payload starting with 'P' (not 'Z' or "MUTATED").
	first := make([]byte, 1)
	if n, err := unix.Read(readEnds[0], first); err != nil || n != 1 || first[0] != 'P' {
		t.Fatalf("cloned payload first byte = (%q, %v), want 'P'", first, err)
	}
}

func TestWlrFinishedUpgradesToLateExtAndExtFinishedClearsSelection(t *testing.T) {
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

	var selEvents []*data.Offer
	dev := data.New(conn, data.Handler{
		OnSelection: func(o *data.Offer) {
			selEvents = append(selEvents, o)
		},
	})
	defer dev.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)                   // 3
	dev.HandleGlobal(reg, 2, wlr.DataControlManagerV1Interface.Name, 2) // 4
	dev.BindSeat(core.SeatFromObject(seatObj))                          // wlrDev 5
	// Late extMgr arrival MUST NOT hot-swap live wlrDev (#61).
	dev.HandleGlobal(reg, 3, wp.DataControlManagerV1Interface.Name, 1) // extMgr 6
	_ = conn.Flush()
	_ = readWireOps(fds[1])

	const wlrDevID = 5
	const extMgrID = 6

	// Deliver wlr selection, then wlr finished -> clears wlr selection AND upgrades to extDev (ID 7).
	ev := emitServerOffer(nil, wlrDevID, 0xff000001, "text/plain", 1, true)
	ev = appendWlMsg(ev, wlrDevID, 2, nil) // wlr finished
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()
	_ = conn.Flush()

	if dev.Selection() != nil || !dev.HasDataControl() {
		t.Fatalf("after wlr finished with late extMgr: sel=%v hasDC=%v", dev.Selection(), dev.HasDataControl())
	}
	ops := readWireOps(fds[1])
	createdExt := false
	for _, op := range ops {
		if op[0] == extMgrID && op[1] == 1 {
			createdExt = true
		}
	}
	if !createdExt {
		t.Fatalf("expected extMgr.get_data_device after wlr finished: ops=%v", ops)
	}

	// Now deliver ext selection (extDev ID 7), then ext finished -> clears selection & notifies OnSelection(nil).
	const extDevID = 7
	ev = emitServerOffer(nil, extDevID, 0xff000002, "text/plain", 1, true)
	ev = appendWlMsg(ev, extDevID, 2, nil) // ext finished
	_, _ = unix.Write(fds[1], ev)
	_ = conn.ReadEvents()
	_ = conn.DispatchPending()

	if dev.Selection() != nil || dev.HasDataControl() {
		t.Fatalf("after ext finished: sel=%v hasDC=%v", dev.Selection(), dev.HasDataControl())
	}
	if len(selEvents) != 4 || selEvents[1] != nil || selEvents[3] != nil {
		t.Fatalf("selEvents = %v, want [wlrOffer, nil, extOffer, nil]", selEvents)
	}
}
