//go:build linux

package wire_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wp"
	"ekesti.dev/wlx/proto/xdg"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
)

func buildWireMsg(objID uint32, opcode uint16, payload []byte) []byte {
	size := 8 + len(payload)
	out := make([]byte, size)
	binary.LittleEndian.PutUint32(out[0:4], objID)
	binary.LittleEndian.PutUint32(out[4:8], (uint32(size)<<16)|uint32(opcode))
	copy(out[8:], payload)
	return out
}

func appendWireStr(b []byte, s string) []byte {
	n := len(s) + 1
	b = binary.LittleEndian.AppendUint32(b, uint32(n))
	b = append(b, s...)
	b = append(b, 0)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

func sendRaw(t *testing.T, fd int, data []byte, fds ...int) {
	t.Helper()
	var oob []byte
	if len(fds) > 0 {
		oob = unix.UnixRights(fds...)
	}
	n, err := unix.SendmsgN(fd, data, oob, nil, unix.MSG_NOSIGNAL)
	if err != nil || n != len(data) {
		t.Fatalf("sendRaw failed: n=%d/%d err=%v", n, len(data), err)
	}
}

func recvRaw(t *testing.T, fd int) ([]byte, []int) {
	t.Helper()
	buf := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(16*4))
	n, oobn, _, _, err := unix.Recvmsg(fd, buf, oob, unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		t.Fatalf("recvRaw: %v", err)
	}
	var fds []int
	if oobn > 0 {
		scms, err := unix.ParseSocketControlMessage(oob[:oobn])
		if err != nil {
			t.Fatalf("ParseSocketControlMessage: %v", err)
		}
		for _, scm := range scms {
			got, err := unix.ParseUnixRights(&scm)
			if err == nil {
				fds = append(fds, got...)
			}
		}
	}
	return buf[:n], fds
}

func makeMemFD(t *testing.T, content string) int {
	t.Helper()
	fd, err := unix.MemfdCreate("wlx-test", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("MemfdCreate: %v", err)
	}
	if _, err := unix.Write(fd, []byte(content)); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("Write memfd: %v", err)
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("Seek memfd: %v", err)
	}
	return fd
}

func readAllAndClose(t *testing.T, fd int) string {
	t.Helper()
	defer unix.Close(fd)
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	var buf bytes.Buffer
	tmp := make([]byte, 128)
	for {
		n, err := unix.Read(fd, tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if n == 0 || err != nil {
			break
		}
	}
	return buf.String()
}

func TestWireZombieCooldownAndFDDraining(t *testing.T) {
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

	// Create wl_registry (ID 2), bind seat (ID 3), create two keyboards (ID 4 and ID 5).
	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}
	seatObj, err := reg.Bind(1, &core.SeatInterface, 7)
	if err != nil {
		t.Fatalf("Bind seat: %v", err)
	}
	seat := core.SeatFromObject(seatObj)
	kbA, err := seat.GetKeyboard()
	if err != nil {
		t.Fatalf("GetKeyboard A: %v", err)
	}
	kbB, err := seat.GetKeyboard()
	if err != nil {
		t.Fatalf("GetKeyboard B: %v", err)
	}
	idA := kbA.ID()
	idB := kbB.ID()

	// Destroy kbA locally (enters zombie state; ID must NOT be reused before delete_id).
	if err := kbA.Release(); err != nil {
		t.Fatalf("kbA.Release: %v", err)
	}
	// Creating another object before delete_id must get a fresh ID != idA.
	cb, err := disp.Sync()
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if cb.ID() == idA {
		t.Fatalf("reused destroyed ID %d before wl_display.delete_id!", idA)
	}

	var gotBKeymap string
	kbB.SetListener(core.KeyboardListener{
		Keymap: func(format uint32, fd int, size uint32) {
			gotBKeymap = readAllAndClose(t, fd)
		},
	})

	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	// Drain client requests on mock server.
	_, _ = recvRaw(t, serverFD)

	// Mock server sends:
	// 1. In-flight wl_keyboard.keymap(format=1, fd=fdA, size=4) to ZOMBIE kbA!
	// 2. Live wl_keyboard.keymap(format=1, fd=fdB, size=5) to LIVE kbB!
	// 3. wl_display.delete_id(idA)
	fdA := makeMemFD(t, "DEAD")
	fdB := makeMemFD(t, "ALIVE")
	defer unix.Close(fdA)
	defer unix.Close(fdB)

	var pA, pB, pDel []byte
	pA = binary.LittleEndian.AppendUint32(pA, core.KeyboardKeymapFormatXkbV1)
	pA = binary.LittleEndian.AppendUint32(pA, 4)
	pB = binary.LittleEndian.AppendUint32(pB, core.KeyboardKeymapFormatXkbV1)
	pB = binary.LittleEndian.AppendUint32(pB, 5)
	pDel = binary.LittleEndian.AppendUint32(pDel, idA)

	var wireBatch []byte
	wireBatch = append(wireBatch, buildWireMsg(idA, 0, pA)...)
	wireBatch = append(wireBatch, buildWireMsg(idB, 0, pB)...)
	wireBatch = append(wireBatch, buildWireMsg(1, 1, pDel)...) // wl_display.delete_id
	sendRaw(t, serverFD, wireBatch, fdA, fdB)

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}

	if gotBKeymap != "ALIVE" {
		t.Fatalf("kbB received wrong keymap %q (want %q) — zombie FD draining failed!", gotBKeymap, "ALIVE")
	}

	// Now that delete_id(idA) was processed, allocating a new object MUST recycle idA.
	recycled, err := disp.Sync()
	if err != nil {
		t.Fatalf("Sync after delete_id: %v", err)
	}
	if recycled.ID() != idA {
		t.Fatalf("expected recycled ID %d after delete_id, got %d", idA, recycled.ID())
	}
}

func TestWireServerCreatedObjectAndOutboundFDDup(t *testing.T) {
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
	shmObj, _ := reg.Bind(2, &core.ShmInterface, 1)
	shm := core.ShmFromObject(shmObj)
	ddObj, _ := reg.Bind(3, &core.DataDeviceInterface, 3)
	dd := core.DataDeviceFromObject(ddObj)

	// Outbound FD: caller closes fd BEFORE Flush(); wire must have dup'd it!
	outFD := makeMemFD(t, "SHM-POOL")
	if _, err := shm.CreatePool(outFD, 8); err != nil {
		t.Fatalf("CreatePool: %v", err)
	}
	_ = unix.Close(outFD) // Intentionally close before Flush!

	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	_, srvFDs := recvRaw(t, serverFD)
	if len(srvFDs) != 1 {
		t.Fatalf("server expected 1 fd, got %d", len(srvFDs))
	}
	if got := readAllAndClose(t, srvFDs[0]); got != "SHM-POOL" {
		t.Fatalf("server read %q from dup'd fd, want SHM-POOL", got)
	}

	// Server-created object (0xFF000001) via wl_data_device.data_offer event,
	// delivered split across 2 partial sends!
	const serverOfferID = 0xFF000001
	var gotOffer core.DataOffer
	var gotMime string
	dd.SetListener(core.DataDeviceListener{
		DataOffer: func(id core.DataOffer) {
			gotOffer = id
			id.SetListener(core.DataOfferListener{
				Offer: func(mimeType string) {
					gotMime = mimeType
				},
			})
		},
	})

	var pNew, pOffer []byte
	pNew = binary.LittleEndian.AppendUint32(pNew, serverOfferID)
	pOffer = appendWireStr(pOffer, "text/plain;charset=utf-8")

	combined := append(buildWireMsg(dd.ID(), 0, pNew), buildWireMsg(serverOfferID, 0, pOffer)...)
	// Split right in the middle of the first message header!
	sendRaw(t, serverFD, combined[:5])
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents part 1: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending part 1: %v", err)
	}
	sendRaw(t, serverFD, combined[5:])
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents part 2: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending part 2: %v", err)
	}

	if gotOffer.ID() != serverOfferID {
		t.Fatalf("got server offer ID %#x, want %#x", gotOffer.ID(), serverOfferID)
	}
	if gotMime != "text/plain;charset=utf-8" {
		t.Fatalf("got mime %q, want text/plain;charset=utf-8", gotMime)
	}
}

func TestWireProtocolError(t *testing.T) {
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

	var p []byte
	p = binary.LittleEndian.AppendUint32(p, 1) // object_id = wl_display
	p = binary.LittleEndian.AppendUint32(p, core.DisplayErrorInvalidMethod)
	p = appendWireStr(p, "bad opcode")
	sendRaw(t, serverFD, buildWireMsg(1, 0, p))

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	err = conn.DispatchPending()
	var pe *wlx.ProtocolError
	if !errors.As(err, &pe) {
		t.Fatalf("expected *wlx.ProtocolError, got %v", err)
	}
	if pe.Interface != "wl_display" || pe.Code != core.DisplayErrorInvalidMethod || pe.Message != "bad opcode" {
		t.Fatalf("unexpected ProtocolError: %+v", pe)
	}
}

func TestWireFlushMoreThan64FDs(t *testing.T) {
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
	shmObj, _ := reg.Bind(1, &core.ShmInterface, 1)
	shm := core.ShmFromObject(shmObj)

	const count = 80
	for i := 0; i < count; i++ {
		fd := makeMemFD(t, fmt.Sprintf("FD-%02d", i))
		if _, err := shm.CreatePool(fd, 5); err != nil {
			_ = unix.Close(fd)
			t.Fatalf("CreatePool[%d]: %v", i, err)
		}
		_ = unix.Close(fd)
	}

	// Flush on a goroutine in case socket buffer fills while server drains.
	flushErr := make(chan error, 1)
	go func() { flushErr <- conn.Flush() }()

	var gotFDs []int
	maxFDsInOneRecv := 0
	firstBatchBytes := 0
	buf := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(128*4))
	for len(gotFDs) < count {
		n, oobn, _, _, rerr := unix.Recvmsg(serverFD, buf, oob, unix.MSG_CMSG_CLOEXEC)
		if rerr != nil {
			t.Fatalf("server recvmsg: %v", rerr)
		}
		if firstBatchBytes == 0 && n > 0 {
			firstBatchBytes = n
		}
		if oobn > 0 {
			scms, _ := unix.ParseSocketControlMessage(oob[:oobn])
			batchFDs := 0
			for _, scm := range scms {
				if r, perr := unix.ParseUnixRights(&scm); perr == nil {
					gotFDs = append(gotFDs, r...)
					batchFDs += len(r)
				}
			}
			if batchFDs > maxFDsInOneRecv {
				maxFDsInOneRecv = batchFDs
			}
		}
		if n == 0 && oobn == 0 {
			break
		}
	}
	if err := <-flushErr; err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if maxFDsInOneRecv > 28 {
		t.Fatalf("single sendmsg exceeded libwayland MAX_FDS_OUT (28): got %d FDs", maxFDsInOneRecv)
	}
	if firstBatchBytes < 28*16 {
		t.Fatalf("expected first FD batch to pace its message bytes together (>=%dB), got %dB", 28*16, firstBatchBytes)
	}
	if len(gotFDs) != count {
		t.Fatalf("server received %d FDs, want %d", len(gotFDs), count)
	}
	for i, fd := range gotFDs {
		want := fmt.Sprintf("FD-%02d", i)
		if got := readAllAndClose(t, fd); got != want {
			t.Fatalf("FD[%d] = %q, want %q", i, got, want)
		}
	}
}

func TestWireMalformedHeaderNotBlockedByPrepareRead(t *testing.T) {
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

	// Send an 8-byte header declaring invalid message size 4 (< headerSize).
	var bad [8]byte
	binary.LittleEndian.PutUint32(bad[0:4], 1)
	binary.LittleEndian.PutUint32(bad[4:8], 4<<16)
	sendRaw(t, serverFD, bad[:])

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	ready, err := conn.PrepareRead()
	if err != nil {
		t.Fatalf("PrepareRead: %v", err)
	}
	if ready {
		t.Fatalf("PrepareRead returned ready=true with malformed header queued; caller would hang in poll")
	}
	if err := conn.DispatchPending(); err == nil {
		t.Fatalf("DispatchPending expected framing error for size=4 header, got nil")
	}
}

func TestWireStaleHandleAfterIDRecycleAndDuplicateDeleteID(t *testing.T) {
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
	comp := core.CompositorFromObject(compObj)

	surfA, err := comp.CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface A: %v", err)
	}
	idA := surfA.ID()
	if err := surfA.Destroy(); err != nil {
		t.Fatalf("Destroy A: %v", err)
	}

	// Server sends DUPLICATE delete_id(idA) twice!
	var pDel []byte
	pDel = binary.LittleEndian.AppendUint32(pDel, idA)
	dupDel := append(buildWireMsg(1, 1, pDel), buildWireMsg(1, 1, pDel)...)
	sendRaw(t, serverFD, dupDel)
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}

	// Next two allocations must recycle idA ONCE and get a fresh ID for the second.
	surfB, err := comp.CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface B: %v", err)
	}
	surfC, err := comp.CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface C: %v", err)
	}
	if surfB.ID() != idA {
		t.Fatalf("expected surfB to recycle ID %d, got %d", idA, surfB.ID())
	}
	if surfC.ID() == surfB.ID() {
		t.Fatalf("duplicate delete_id caused ID collision: surfB=%d surfC=%d", surfB.ID(), surfC.ID())
	}

	// Stale handle surfA (same numeric ID as live surfB!) must be rejected with ErrDestroyed.
	if err := surfA.Commit(); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("stale surfA.Commit() = %v, want ErrDestroyed", err)
	}
	if err := surfA.Destroy(); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("stale surfA.Destroy() = %v, want ErrDestroyed", err)
	}
	// Live surfB must remain unaffected.
	if err := surfB.Commit(); err != nil {
		t.Fatalf("live surfB.Commit() failed: %v", err)
	}
}

func TestWireZombieParentServerCreatedChild(t *testing.T) {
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
	ddObj, _ := reg.Bind(1, &core.DataDeviceInterface, 3)
	dd := core.DataDeviceFromObject(ddObj)
	cb, _ := disp.Sync()

	// Destroy wl_data_device (enters zombie state).
	if err := dd.Release(); err != nil {
		t.Fatalf("dd.Release: %v", err)
	}

	cbDone := false
	cb.SetListener(core.CallbackListener{
		Done: func(uint32) { cbDone = true },
	})

	// Server sends in-flight data_offer(0xFF000001) on ZOMBIE dd, followed by
	// offer("text/plain") on the orphaned child 0xFF000001, followed by live cb.done!
	const orphanID = 0xFF000001
	var pNew, pOffer, pDone []byte
	pNew = binary.LittleEndian.AppendUint32(pNew, orphanID)
	pOffer = appendWireStr(pOffer, "text/plain")
	pDone = binary.LittleEndian.AppendUint32(pDone, 42)

	var batch []byte
	batch = append(batch, buildWireMsg(dd.ID(), 0, pNew)...)
	batch = append(batch, buildWireMsg(orphanID, 0, pOffer)...)
	batch = append(batch, buildWireMsg(cb.ID(), 0, pDone)...)
	sendRaw(t, serverFD, batch)

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending crashed on zombie-parent server child: %v", err)
	}
	if !cbDone {
		t.Fatalf("live callback after zombie orphan events did not fire")
	}
}

func TestWireCloseInsideEventHandler(t *testing.T) {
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
	cb1, _ := disp.Sync()
	cb2, _ := disp.Sync()

	cb2Fired := false
	cb1.SetListener(core.CallbackListener{
		Done: func(uint32) { _ = conn.Close() },
	})
	cb2.SetListener(core.CallbackListener{
		Done: func(uint32) { cb2Fired = true },
	})

	var p []byte
	p = binary.LittleEndian.AppendUint32(p, 1)
	sendRaw(t, serverFD, append(buildWireMsg(cb1.ID(), 0, p), buildWireMsg(cb2.ID(), 0, p)...))

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	err = conn.DispatchPending()
	if !errors.Is(err, wlx.ErrDisconnected) {
		t.Fatalf("DispatchPending after Close in handler = %v, want ErrDisconnected", err)
	}
	if cb2Fired {
		t.Fatalf("second handler fired after Close()")
	}
}

func TestWireNoFDLeaks(t *testing.T) {
	countOpenFDs := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("cannot read /proc/self/fd: %v", err)
		}
		return len(entries)
	}

	before := countOpenFDs()
	for iter := 0; iter < 50; iter++ {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Socketpair: %v", err)
		}
		serverFD := fds[1]
		conn, err := wire.ConnectFD(fds[0])
		if err != nil {
			_ = unix.Close(serverFD)
			t.Fatalf("ConnectFD: %v", err)
		}

		disp := core.DisplayFromObject(conn.Display())
		reg, _ := disp.GetRegistry()
		shmObj, _ := reg.Bind(1, &core.ShmInterface, 1)
		seatObj, _ := reg.Bind(2, &core.SeatInterface, 7)
		kb, _ := core.SeatFromObject(seatObj).GetKeyboard()
		_ = kb.Release() // zombie!

		outFD := makeMemFD(t, "OUT")
		_, _ = core.ShmFromObject(shmObj).CreatePool(outFD, 3)
		_ = unix.Close(outFD)
		if err := conn.Flush(); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		_, srvFDs := recvRaw(t, serverFD)
		for _, f := range srvFDs {
			_ = unix.Close(f)
		}

		// Send zombie FD event so wire must drain & close it.
		inFD := makeMemFD(t, "ZOMBIE")
		var p []byte
		p = binary.LittleEndian.AppendUint32(p, core.KeyboardKeymapFormatXkbV1)
		p = binary.LittleEndian.AppendUint32(p, 6)
		sendRaw(t, serverFD, buildWireMsg(kb.ID(), 0, p), inFD)
		_ = unix.Close(inFD)

		if err := conn.ReadEvents(); err != nil {
			t.Fatalf("ReadEvents: %v", err)
		}
		if err := conn.DispatchPending(); err != nil {
			t.Fatalf("DispatchPending: %v", err)
		}
		_ = conn.Close()
		_ = unix.Close(serverFD)
	}
	after := countOpenFDs()
	if after != before {
		t.Fatalf("FD leak detected across 50 iterations: before=%d after=%d (delta=%+d)", before, after, after-before)
	}
}

func TestWireBidirectionalFlushNoDeadlock(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	serverFD := fds[1]
	defer unix.Close(serverFD)

	// Shrink socket buffers so both directions saturate quickly.
	_ = unix.SetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_SNDBUF, 4096)
	_ = unix.SetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_RCVBUF, 4096)
	_ = unix.SetsockoptInt(serverFD, unix.SOL_SOCKET, unix.SO_SNDBUF, 4096)
	_ = unix.SetsockoptInt(serverFD, unix.SOL_SOCKET, unix.SO_RCVBUF, 4096)

	conn, err := wire.ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	compObj, _ := reg.Bind(1, &core.CompositorInterface, 4)
	surf, _ := core.CompositorFromObject(compObj).CreateSurface()

	// Queue enough outbound bytes to overflow the shrunk client send buffer.
	for i := 0; i < 4000; i++ {
		if err := surf.Commit(); err != nil {
			t.Fatalf("Commit[%d]: %v", i, err)
		}
	}

	// Mock server first sends a large burst of wl_registry.global events before
	// draining client requests — if client Flush only polled POLLOUT, both sides
	// would deadlock!
	serverDone := make(chan error, 1)
	go func() {
		var ev []byte
		ev = binary.LittleEndian.AppendUint32(ev, 1)
		ev = appendWireStr(ev, "wl_compositor")
		ev = binary.LittleEndian.AppendUint32(ev, 4)
		msg := buildWireMsg(reg.ID(), 0, ev)
		var burst []byte
		for i := 0; i < 600; i++ {
			burst = append(burst, msg...)
		}
		// Write burst in blocking chunks while client is flushing.
		for off := 0; off < len(burst); {
			n, werr := unix.Write(serverFD, burst[off:])
			if werr != nil {
				serverDone <- werr
				return
			}
			off += n
		}
		// Now drain client bytes until socket stays quiet briefly.
		tmp := make([]byte, 4096)
		_ = unix.SetNonblock(serverFD, true)
		quiet := 0
		for quiet < 10 {
			n, rerr := unix.Read(serverFD, tmp)
			if n > 0 {
				quiet = 0
				continue
			}
			if errors.Is(rerr, unix.EAGAIN) {
				quiet++
				time.Sleep(2 * time.Millisecond)
				continue
			}
			break
		}
		serverDone <- nil
	}()

	flushDone := make(chan error, 1)
	go func() { flushDone <- conn.Flush() }()

	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("Flush failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Flush deadlocked on bidirectional full socket!")
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("mock server error: %v", err)
	}
}

func TestWireMalformedInputsNeverPanicOrLeakFDs(t *testing.T) {
	countOpenFDs := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("cannot read /proc/self/fd: %v", err)
		}
		return len(entries)
	}
	before := countOpenFDs()

	cases := []struct {
		name      string
		raw       []byte
		fd        bool
		closePeer bool
	}{
		{"size_too_small", []byte{1, 0, 0, 0, 0, 0, 4, 0}, false, false},
		{"size_unaligned", []byte{1, 0, 0, 0, 0, 0, 10, 0, 0, 0}, false, false},
		{"unknown_object", buildWireMsg(999, 0, nil), false, false},
		{"bad_opcode", buildWireMsg(2, 99, nil), false, false},
		{"truncated_string", buildWireMsg(2, 0, []byte{1, 0, 0, 0, 20, 0, 0, 0, 'a', 'b', 'c', 0}), false, false},
		{"missing_nul_string", buildWireMsg(2, 0, []byte{1, 0, 0, 0, 4, 0, 0, 0, 'a', 'b', 'c', 'd', 1, 0, 0, 0}), false, false},
		{"trailing_garbage", buildWireMsg(2, 1, []byte{1, 0, 0, 0, 2, 0, 0, 0}), false, false},
		{"invalid_server_new_id", buildWireMsg(3, 0, []byte{5, 0, 0, 0}), false, false},
		{"missing_fd_on_eof", buildWireMsg(4, 0, []byte{1, 0, 0, 0, 4, 0, 0, 0}), false, true},
		{"truncated_after_fd", buildWireMsg(4, 0, []byte{1, 0, 0, 0}), true, false},
	}

	for _, tc := range cases {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Socketpair: %v", err)
		}
		conn, err := wire.ConnectFD(fds[0])
		if err != nil {
			_ = unix.Close(fds[1])
			t.Fatalf("ConnectFD: %v", err)
		}
		disp := core.DisplayFromObject(conn.Display())
		reg, _ := disp.GetRegistry()                     // ID 2
		_, _ = reg.Bind(1, &core.DataDeviceInterface, 3) // ID 3
		_, _ = reg.Bind(2, &core.KeyboardInterface, 7)   // ID 4

		if tc.fd {
			mfd := makeMemFD(t, "LEAK")
			sendRaw(t, fds[1], tc.raw, mfd)
			_ = unix.Close(mfd)
		} else {
			sendRaw(t, fds[1], tc.raw)
		}
		peerClosed := false
		if tc.closePeer {
			_ = unix.Close(fds[1])
			peerClosed = true
		}
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err == nil {
			t.Errorf("case %q: expected decode/framing error, got nil", tc.name)
		}
		_ = conn.Close()
		if !peerClosed {
			_ = unix.Close(fds[1])
		}
	}

	after := countOpenFDs()
	if after != before {
		t.Fatalf("FD leak on malformed inputs: before=%d after=%d", before, after)
	}
}

func TestWireLiveCompositorRoundtrip(t *testing.T) {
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

	globals := make(map[string]uint32)
	var compositorName, wmBaseName, dmabufName, syncobjName uint32
	reg.SetListener(core.RegistryListener{
		Global: func(name uint32, iface string, version uint32) {
			globals[iface] = version
			switch iface {
			case core.CompositorInterface.Name:
				compositorName = name
			case xdg.WmBaseInterface.Name:
				wmBaseName = name
			case wp.LinuxDmabufV1Interface.Name:
				dmabufName = name
			case wp.LinuxDrmSyncobjManagerV1Interface.Name:
				syncobjName = name
			}
		},
	})

	if err := conn.Roundtrip(); err != nil {
		t.Fatalf("Roundtrip: %v", err)
	}

	t.Logf("wire discovered %d globals (dmabuf v%d, syncobj v%d)",
		len(globals),
		globals[wp.LinuxDmabufV1Interface.Name],
		globals[wp.LinuxDrmSyncobjManagerV1Interface.Name],
	)
	if compositorName == 0 || wmBaseName == 0 {
		t.Fatalf("missing core globals: compositor=%d xdg_wm_base=%d", compositorName, wmBaseName)
	}

	// Bind wl_compositor and create+destroy a wl_surface, then roundtrip to verify clean delete_id.
	compObj, err := reg.Bind(compositorName, &core.CompositorInterface, min(globals[core.CompositorInterface.Name], core.CompositorInterface.Version))
	if err != nil {
		t.Fatalf("Bind compositor: %v", err)
	}
	comp := core.CompositorFromObject(compObj)
	surf, err := comp.CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface: %v", err)
	}
	if err := surf.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := surf.Destroy(); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	// If dmabuf v4+ is advertised, bind it and test receiving default feedback!
	if dmabufName != 0 && globals[wp.LinuxDmabufV1Interface.Name] >= 4 {
		dmObj, err := reg.Bind(dmabufName, &wp.LinuxDmabufV1Interface, 4)
		if err != nil {
			t.Fatalf("Bind dmabuf: %v", err)
		}
		dm := wp.LinuxDmabufV1FromObject(dmObj)
		fb, err := dm.GetDefaultFeedback()
		if err != nil {
			t.Fatalf("GetDefaultFeedback: %v", err)
		}
		var gotTableSize uint32
		var tranches int
		var fbDone bool
		fb.SetListener(wp.LinuxDmabufFeedbackV1Listener{
			FormatTable: func(fd int, size uint32) {
				gotTableSize = size
				_ = unix.Close(fd)
			},
			TrancheDone: func() { tranches++ },
			Done:        func() { fbDone = true },
		})
		if err := conn.Roundtrip(); err != nil {
			t.Fatalf("dmabuf feedback Roundtrip: %v", err)
		}
		_ = fb.Destroy()
		_ = dm.Destroy()
		if !fbDone || gotTableSize == 0 || tranches == 0 {
			t.Fatalf("incomplete dmabuf feedback: done=%v tableSize=%d tranches=%d", fbDone, gotTableSize, tranches)
		}
		t.Logf("dmabuf v4 feedback ok: format_table=%d bytes (%d entries), tranches=%d", gotTableSize, gotTableSize/16, tranches)
	}
	_ = syncobjName

	if err := conn.Roundtrip(); err != nil {
		t.Fatalf("final Roundtrip: %v", err)
	}

	// Verify libwayland-client.so was NEVER loaded into this process!
	maps, err := os.ReadFile("/proc/self/maps")
	if err == nil && strings.Contains(string(maps), "libwayland-client") {
		t.Fatalf("libwayland-client.so unexpectedly loaded in pure-Go wire test!")
	}
}

func TestWireProtocolErrorPreservedOnImmediatePeerEOF(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	serverFD := fds[1]
	conn, err := wire.ConnectFD(fds[0])
	if err != nil {
		_ = unix.Close(serverFD)
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	// Real compositors write wl_display.error and immediately close(client_fd).
	var payload []byte
	payload = binary.LittleEndian.AppendUint32(payload, 1)
	payload = binary.LittleEndian.AppendUint32(payload, 7)
	payload = appendWireStr(payload, "invalid buffer transform")
	sendRaw(t, serverFD, buildWireMsg(1, 0, payload))
	_ = unix.Close(serverFD)

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents swallowed buffered error with: %v", err)
	}
	err = conn.DispatchPending()
	var pe *wlx.ProtocolError
	if !errors.As(err, &pe) || pe.Code != 7 || pe.Message != "invalid buffer transform" {
		t.Fatalf("DispatchPending = %v, want ProtocolError(code=7, 'invalid buffer transform')", err)
	}
}

func TestWireCloseWakesBlockedRoundtrip(t *testing.T) {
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

	const waiters = 16
	done := make(chan error, waiters)
	for i := 0; i < waiters; i++ {
		go func() {
			done <- conn.Roundtrip()
		}()
	}

	time.Sleep(30 * time.Millisecond)
	_ = conn.Close()

	deadline := time.After(2 * time.Second)
	for i := 0; i < waiters; i++ {
		select {
		case err := <-done:
			if !errors.Is(err, wlx.ErrDisconnected) {
				t.Fatalf("Roundtrip waiter %d after Close = %v, want ErrDisconnected", i, err)
			}
		case <-deadline:
			t.Fatalf("Close() only woke %d of %d goroutines blocked in Roundtrip()", i, waiters)
		}
	}
}

func TestWireConcurrentLiveRoundtrips(t *testing.T) {
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == "" {
		t.Skip("no live Wayland display available")
	}
	conn, err := wire.Connect(wlx.Options{})
	if err != nil {
		t.Fatalf("wire.Connect: %v", err)
	}
	defer conn.Close()

	const n = 16
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			errs <- conn.Roundtrip()
		}()
	}
	deadline := time.After(5 * time.Second)
	for i := 0; i < n; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("concurrent Roundtrip %d failed: %v", i, err)
			}
		case <-deadline:
			t.Fatalf("concurrent Roundtrip hung: only %d of %d returned", i, n)
		}
	}
}

// TestWireUnhandledNewIDDestroyedAndCleanedUp verifies finding #32/#33 on wire:
// when an event carrying a server-created new_id targets an object with a nil
// handler, wire sends its protocol destructor, marks it zombie so follow-up
// events drain cleanly, and does not leave a live orphan.
func TestWireUnhandledNewIDDestroyedAndCleanedUp(t *testing.T) {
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

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	ddObj, _ := reg.Bind(1, &core.DataDeviceInterface, 3)
	// Intentionally leave ddObj with nil handler!
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	_, _ = recvRaw(t, fds[1])

	const offerID = 0xFF000001
	var pNew, pOffer, pSel []byte
	pNew = binary.LittleEndian.AppendUint32(pNew, offerID)
	pOffer = appendWireStr(pOffer, "text/plain")
	pSel = binary.LittleEndian.AppendUint32(pSel, offerID)
	batch := append(buildWireMsg(ddObj.ID(), 0, pNew), buildWireMsg(offerID, 0, pOffer)...)
	batch = append(batch, buildWireMsg(ddObj.ID(), 5, pSel)...)
	sendRaw(t, fds[1], batch)

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush destructor: %v", err)
	}
	raw, _ := recvRaw(t, fds[1])
	// wl_data_offer.destroy is opcode 2 (8 bytes: [offerID][8<<16 | 2]).
	want := buildWireMsg(offerID, 2, nil)
	if !bytes.Equal(raw, want) {
		t.Fatalf("expected wl_data_offer.destroy (%x) on wire, got %x", want, raw)
	}
}

// TestWireDelayedFDReadinessLiveAndZombie verifies finding #38:
// message readiness requires BOTH bytes and required FDs for both live and
// zombie events, and EOF while missing FDs produces a fatal error without leaking FDs.
func TestWireDelayedFDReadinessLiveAndZombie(t *testing.T) {
	countOpenFDs := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("cannot read /proc/self/fd: %v", err)
		}
		return len(entries)
	}
	beforeFDs := countOpenFDs()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	conn, err := wire.ConnectFD(fds[0])
	if err != nil {
		_ = unix.Close(fds[1])
		t.Fatalf("ConnectFD: %v", err)
	}

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 7)
	seat := core.SeatFromObject(seatObj)
	kbZombie, _ := seat.GetKeyboard()
	kbLive, _ := seat.GetKeyboard()
	_ = kbZombie.Release()

	var gotKeymap string
	kbLive.SetListener(core.KeyboardListener{
		Keymap: func(format uint32, fd int, size uint32) {
			gotKeymap = readAllAndClose(t, fd)
		},
	})

	// Send BOTH zombie keymap and live keymap bytes FIRST with 0 FDs!
	var pZ, pL []byte
	pZ = binary.LittleEndian.AppendUint32(pZ, core.KeyboardKeymapFormatXkbV1)
	pZ = binary.LittleEndian.AppendUint32(pZ, 4)
	pL = binary.LittleEndian.AppendUint32(pL, core.KeyboardKeymapFormatXkbV1)
	pL = binary.LittleEndian.AppendUint32(pL, 5)
	sendRaw(t, fds[1], append(buildWireMsg(kbZombie.ID(), 0, pZ), buildWireMsg(kbLive.ID(), 0, pL)...))

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents 1: %v", err)
	}
	// Zombie message is waiting for its FD -> PrepareRead MUST report ready=true (need more socket I/O).
	if ready, err := conn.PrepareRead(); err != nil || !ready {
		t.Fatalf("PrepareRead with missing zombie FD: ready=%v err=%v, want true, nil", ready, err)
	}
	conn.CancelRead()
	// DispatchPending MUST keep zombie message queued without error or misaligning FDs.
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending with delayed FD: %v", err)
	}
	if gotKeymap != "" {
		t.Fatalf("live keymap fired prematurely")
	}

	// Now deliver both FDs alongside a trailing wl_callback.done event!
	cb, _ := disp.Sync()
	cbDone := false
	cb.SetListener(core.CallbackListener{
		Done: func(uint32) { cbDone = true },
	})
	fdZ := makeMemFD(t, "DEAD")
	fdL := makeMemFD(t, "ALIVE")
	var pDone []byte
	pDone = binary.LittleEndian.AppendUint32(pDone, 99)
	sendRaw(t, fds[1], buildWireMsg(cb.ID(), 0, pDone), fdZ, fdL)
	_ = unix.Close(fdZ)
	_ = unix.Close(fdL)

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents 2: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending 2: %v", err)
	}
	if gotKeymap != "ALIVE" {
		t.Fatalf("gotKeymap = %q, want %q", gotKeymap, "ALIVE")
	}
	if !cbDone {
		t.Fatalf("trailing callback did not fire")
	}

	// EOF with a buffered message missing an FD (and another FD already queued for a 2nd message)
	// must return a fatal error and close all queued FDs.
	fdOrphan := makeMemFD(t, "ORPHAN")
	// Send two keymaps (requiring 2 FDs) with only 1 FD, then close peer socket.
	sendRaw(t, fds[1], append(buildWireMsg(kbLive.ID(), 0, pL), buildWireMsg(kbLive.ID(), 0, pL)...), fdOrphan)
	_ = unix.Close(fdOrphan)
	_ = unix.Close(fds[1])

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents EOF: %v", err)
	}
	if err := conn.DispatchPending(); err == nil {
		t.Fatalf("expected truncated-FD error on EOF, got nil")
	}
	_ = conn.Close()

	if afterFDs := countOpenFDs(); afterFDs != beforeFDs {
		t.Fatalf("FD leak detected: before=%d after=%d", beforeFDs, afterFDs)
	}
}

// TestWireDuplicateLiveServerIDRejected verifies finding #39:
// duplicate live server IDs are rejected on both live and zombie parents,
// while legitimate reuse after retirement succeeds.
func TestWireDuplicateLiveServerIDRejected(t *testing.T) {
	// 1. Live collision on live parent.
	t.Run("live_parent_collision", func(t *testing.T) {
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
		ddObj, _ := reg.Bind(1, &core.DataDeviceInterface, 3)
		dd := core.DataDeviceFromObject(ddObj)
		dd.SetListener(core.DataDeviceListener{DataOffer: func(core.DataOffer) {}})

		var p []byte
		p = binary.LittleEndian.AppendUint32(p, 0xFF000001)
		sendRaw(t, fds[1], append(buildWireMsg(dd.ID(), 0, p), buildWireMsg(dd.ID(), 0, p)...))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err == nil {
			t.Fatalf("expected error on duplicate live server ID, got nil")
		}
	})

	// 2. Live collision while draining zombie parent.
	t.Run("zombie_parent_collision", func(t *testing.T) {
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
		ddLiveObj, _ := reg.Bind(1, &core.DataDeviceInterface, 3)
		ddZombieObj, _ := reg.Bind(2, &core.DataDeviceInterface, 3)
		ddLive := core.DataDeviceFromObject(ddLiveObj)
		ddZombie := core.DataDeviceFromObject(ddZombieObj)
		ddLive.SetListener(core.DataDeviceListener{DataOffer: func(core.DataOffer) {}})
		_ = ddZombie.Release() // zombie!

		var p []byte
		p = binary.LittleEndian.AppendUint32(p, 0xFF000001)
		// First create 0xFF000001 live on ddLive, then collide via zombie ddZombie!
		sendRaw(t, fds[1], append(buildWireMsg(ddLive.ID(), 0, p), buildWireMsg(ddZombie.ID(), 0, p)...))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err == nil {
			t.Fatalf("expected error on duplicate live server ID via zombie drain, got nil")
		}
	})

	// 3. Legitimate reuse after retirement succeeds and invalidates stale handle.
	t.Run("reuse_after_destroy", func(t *testing.T) {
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
		ddObj, _ := reg.Bind(1, &core.DataDeviceInterface, 3)
		dd := core.DataDeviceFromObject(ddObj)
		var offers []core.DataOffer
		dd.SetListener(core.DataDeviceListener{
			DataOffer: func(o core.DataOffer) { offers = append(offers, o) },
		})

		var p []byte
		p = binary.LittleEndian.AppendUint32(p, 0xFF000001)
		sendRaw(t, fds[1], buildWireMsg(dd.ID(), 0, p))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err != nil {
			t.Fatalf("DispatchPending 1: %v", err)
		}
		if len(offers) != 1 {
			t.Fatalf("expected 1 offer, got %d", len(offers))
		}
		if err := offers[0].Destroy(); err != nil {
			t.Fatalf("offers[0].Destroy: %v", err)
		}

		// Server reuses 0xFF000001 after client destroyed it.
		sendRaw(t, fds[1], buildWireMsg(dd.ID(), 0, p))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err != nil {
			t.Fatalf("DispatchPending reuse: %v", err)
		}
		if len(offers) != 2 {
			t.Fatalf("expected 2 offers, got %d", len(offers))
		}
		// Stale offers[0] must fail with ErrDestroyed; fresh offers[1] succeeds.
		if err := offers[0].Finish(); !errors.Is(err, wlx.ErrDestroyed) {
			t.Fatalf("stale offers[0].Finish = %v, want ErrDestroyed", err)
		}
		if err := offers[1].Finish(); err != nil {
			t.Fatalf("fresh offers[1].Finish = %v, want nil", err)
		}
	})
}

// TestWireIncomingObjectAndVersionValidation verifies finding #40:
// non-nullable null object, unknown object ID, interface mismatch, and
// unsupported event since-versions are rejected, while zombie object refs
// deliver zero wlx.Object{} matching libwayland.
func TestWireIncomingObjectAndVersionValidation(t *testing.T) {
	newConn := func(t *testing.T) (*wire.Conn, int, core.Surface, core.Pointer, core.DataDevice) {
		t.Helper()
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Socketpair: %v", err)
		}
		conn, err := wire.ConnectFD(fds[0])
		if err != nil {
			_ = unix.Close(fds[1])
			t.Fatalf("ConnectFD: %v", err)
		}
		reg, _ := core.DisplayFromObject(conn.Display()).GetRegistry()
		compObj, _ := reg.Bind(1, &core.CompositorInterface, 4)
		surf, _ := core.CompositorFromObject(compObj).CreateSurface()
		ptrObj, _ := reg.Bind(2, &core.PointerInterface, 5) // bound at v5!
		ddObj, _ := reg.Bind(3, &core.DataDeviceInterface, 3)
		return conn, fds[1], surf, core.PointerFromObject(ptrObj), core.DataDeviceFromObject(ddObj)
	}

	t.Run("non_nullable_null_object", func(t *testing.T) {
		conn, srvFD, _, ptr, _ := newConn(t)
		defer conn.Close()
		defer unix.Close(srvFD)
		ptr.SetListener(core.PointerListener{Leave: func(uint32, core.Surface) {}})
		var p []byte
		p = binary.LittleEndian.AppendUint32(p, 1) // serial
		p = binary.LittleEndian.AppendUint32(p, 0) // NULL for non-nullable surface!
		sendRaw(t, srvFD, buildWireMsg(ptr.ID(), 1, p))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err == nil {
			t.Fatalf("expected protocol error for non-nullable NULL object")
		}
	})

	t.Run("unknown_object_id", func(t *testing.T) {
		conn, srvFD, _, ptr, _ := newConn(t)
		defer conn.Close()
		defer unix.Close(srvFD)
		ptr.SetListener(core.PointerListener{Leave: func(uint32, core.Surface) {}})
		var p []byte
		p = binary.LittleEndian.AppendUint32(p, 1)
		p = binary.LittleEndian.AppendUint32(p, 99999) // unknown ID
		sendRaw(t, srvFD, buildWireMsg(ptr.ID(), 1, p))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err == nil {
			t.Fatalf("expected protocol error for unknown object ID")
		}
	})

	t.Run("interface_mismatch", func(t *testing.T) {
		conn, srvFD, surf, _, dd := newConn(t)
		defer conn.Close()
		defer unix.Close(srvFD)
		dd.SetListener(core.DataDeviceListener{Selection: func(core.DataOffer) {}})
		var p []byte
		// wl_data_device.selection expects ?o(wl_data_offer), pass wl_surface ID instead!
		p = binary.LittleEndian.AppendUint32(p, surf.ID())
		sendRaw(t, srvFD, buildWireMsg(dd.ID(), 5, p))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err == nil {
			t.Fatalf("expected protocol error for interface mismatch")
		}
	})

	t.Run("event_since_version_exceeded", func(t *testing.T) {
		conn, srvFD, _, ptr, _ := newConn(t)
		defer conn.Close()
		defer unix.Close(srvFD)
		ptr.SetListener(core.PointerListener{AxisValue120: func(uint32, int32) {}})
		var p []byte
		p = binary.LittleEndian.AppendUint32(p, 0)
		p = binary.LittleEndian.AppendUint32(p, 120)
		// wl_pointer.axis_value120 is opcode 9, since=8; ptr is bound at v5!
		sendRaw(t, srvFD, buildWireMsg(ptr.ID(), 9, p))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err == nil {
			t.Fatalf("expected protocol error for v8 event on v5 pointer")
		}
	})

	t.Run("zombie_object_delivers_zero", func(t *testing.T) {
		conn, srvFD, surf, ptr, dd := newConn(t)
		defer conn.Close()
		defer unix.Close(srvFD)

		var gotLeaveSurf core.Surface
		leaveCalled := false
		ptr.SetListener(core.PointerListener{
			Leave: func(_ uint32, s core.Surface) {
				leaveCalled = true
				gotLeaveSurf = s
			},
		})
		var gotSelOffer core.DataOffer
		selCalled := false
		var createdOffer core.DataOffer
		dd.SetListener(core.DataDeviceListener{
			DataOffer: func(o core.DataOffer) { createdOffer = o },
			Selection: func(o core.DataOffer) {
				selCalled = true
				gotSelOffer = o
			},
		})

		// Create server offer, destroy both surf and offer locally, then receive
		// in-flight events referencing those zombies.
		var pNew []byte
		pNew = binary.LittleEndian.AppendUint32(pNew, 0xFF000005)
		sendRaw(t, srvFD, buildWireMsg(dd.ID(), 0, pNew))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err != nil {
			t.Fatalf("DispatchPending offer: %v", err)
		}
		_ = surf.Destroy()
		_ = createdOffer.Destroy()

		var pLeave, pSel []byte
		pLeave = binary.LittleEndian.AppendUint32(pLeave, 1)
		pLeave = binary.LittleEndian.AppendUint32(pLeave, surf.ID())
		pSel = binary.LittleEndian.AppendUint32(pSel, createdOffer.ID())
		sendRaw(t, srvFD, append(buildWireMsg(ptr.ID(), 1, pLeave), buildWireMsg(dd.ID(), 5, pSel)...))
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err != nil {
			t.Fatalf("DispatchPending zombie refs: %v", err)
		}
		if !leaveCalled || !gotLeaveSurf.IsZero() {
			t.Fatalf("pointer.leave zombie ref: called=%v surf.IsZero=%v", leaveCalled, gotLeaveSurf.IsZero())
		}
		if !selCalled || !gotSelOffer.IsZero() {
			t.Fatalf("data_device.selection zombie ref: called=%v offer.IsZero=%v", selCalled, gotSelOffer.IsZero())
		}
	})
}

// TestWireConcurrentRoundtripsStrictEventOrder verifies finding #41:
// dependent events (data_offer -> offer MIME -> selection) are never dispatched
// out of order or concurrently across concurrent Roundtrip callers, AND
// same-goroutine reentrant Roundtrip/DispatchPending inside a callback succeeds.
func TestWireConcurrentRoundtripsStrictEventOrder(t *testing.T) {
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

	reg, _ := core.DisplayFromObject(conn.Display()).GetRegistry()
	ddObj, _ := reg.Bind(1, &core.DataDeviceInterface, 3)
	dd := core.DataDeviceFromObject(ddObj)
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush setup: %v", err)
	}
	_, _ = recvRaw(t, serverFD)

	const numRoundtrips = 8
	const offerID = 0xFF000041

	var inCallback atomic.Bool
	var overlapDetected atomic.Bool
	var mu sync.Mutex
	var mimes []string
	var selMimes []string

	dd.SetListener(core.DataDeviceListener{
		DataOffer: func(offer core.DataOffer) {
			if !inCallback.CompareAndSwap(false, true) {
				overlapDetected.Store(true)
			}
			defer inCallback.Store(false)
			// Deliberately delay before installing the child listener so any
			// concurrent Roundtrip dispatcher would race ahead if not serialized!
			time.Sleep(15 * time.Millisecond)
			offer.SetListener(core.DataOfferListener{
				Offer: func(mimeType string) {
					if !inCallback.CompareAndSwap(false, true) {
						overlapDetected.Store(true)
					}
					defer inCallback.Store(false)
					mu.Lock()
					mimes = append(mimes, mimeType)
					mu.Unlock()
				},
			})
		},
		Selection: func(offer core.DataOffer) {
			if !inCallback.CompareAndSwap(false, true) {
				overlapDetected.Store(true)
			}
			defer inCallback.Store(false)
			mu.Lock()
			selMimes = append([]string(nil), mimes...)
			mu.Unlock()
		},
	})

	// Mock server reads all 8 sync requests, then writes dependent data_offer +
	// two offer MIME events + selection + all 8 callback.done replies.
	srvDone := make(chan error, 1)
	go func() {
		var syncIDs []uint32
		var buf []byte
		tmp := make([]byte, 4096)
		for len(syncIDs) < numRoundtrips {
			n, rerr := unix.Read(serverFD, tmp)
			if rerr != nil {
				srvDone <- rerr
				return
			}
			buf = append(buf, tmp[:n]...)
			for len(buf) >= 8 {
				objID := binary.LittleEndian.Uint32(buf[0:4])
				word1 := binary.LittleEndian.Uint32(buf[4:8])
				size := int(word1 >> 16)
				op := uint16(word1 & 0xFFFF)
				if len(buf) < size {
					break
				}
				if objID == 1 && op == 0 && size == 12 {
					syncIDs = append(syncIDs, binary.LittleEndian.Uint32(buf[8:12]))
				}
				buf = buf[size:]
			}
		}

		var out []byte
		var pNew, pMime1, pMime2, pSel []byte
		pNew = binary.LittleEndian.AppendUint32(pNew, offerID)
		pMime1 = appendWireStr(pMime1, "text/plain")
		pMime2 = appendWireStr(pMime2, "text/html")
		pSel = binary.LittleEndian.AppendUint32(pSel, offerID)
		out = append(out, buildWireMsg(dd.ID(), 0, pNew)...)
		out = append(out, buildWireMsg(offerID, 0, pMime1)...)
		out = append(out, buildWireMsg(offerID, 0, pMime2)...)
		out = append(out, buildWireMsg(dd.ID(), 5, pSel)...)
		for _, id := range syncIDs {
			var pDone []byte
			pDone = binary.LittleEndian.AppendUint32(pDone, 1)
			out = append(out, buildWireMsg(id, 0, pDone)...)
		}
		_, werr := unix.Write(serverFD, out)
		srvDone <- werr
	}()

	errs := make(chan error, numRoundtrips)
	for i := 0; i < numRoundtrips; i++ {
		go func() {
			errs <- conn.Roundtrip()
		}()
	}

	deadline := time.After(5 * time.Second)
	for i := 0; i < numRoundtrips; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("concurrent Roundtrip %d failed: %v", i, err)
			}
		case <-deadline:
			t.Fatalf("concurrent Roundtrip hung (%d/%d done)", i, numRoundtrips)
		}
	}
	if err := <-srvDone; err != nil {
		t.Fatalf("mock server error: %v", err)
	}
	if overlapDetected.Load() {
		t.Fatalf("concurrent/overlapping event callbacks detected across concurrent Roundtrips")
	}
	if len(selMimes) != 2 || selMimes[0] != "text/plain" || selMimes[1] != "text/html" {
		t.Fatalf("out-of-order dispatch: selection saw mimes=%v, want [text/plain text/html]", selMimes)
	}
}

// TestWireReentrantRoundtripInsideCallback verifies finding #41's reentrancy
// requirement: calling Roundtrip/DispatchPending from inside an event callback
// on the owning goroutine must succeed without deadlocking even when another
// goroutine is concurrently waiting in Roundtrip.
func TestWireReentrantRoundtripInsideCallback(t *testing.T) {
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

	reg, _ := core.DisplayFromObject(conn.Display()).GetRegistry()
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	_, _ = recvRaw(t, serverFD)

	// Mock server answers every wl_display.sync immediately.
	stopSrv := make(chan struct{})
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		tmp := make([]byte, 4096)
		var buf []byte
		for {
			n, rerr := unix.Read(serverFD, tmp)
			if n <= 0 || rerr != nil {
				return
			}
			buf = append(buf, tmp[:n]...)
			for len(buf) >= 8 {
				objID := binary.LittleEndian.Uint32(buf[0:4])
				word1 := binary.LittleEndian.Uint32(buf[4:8])
				size := int(word1 >> 16)
				op := uint16(word1 & 0xFFFF)
				if len(buf) < size {
					break
				}
				if objID == 1 && op == 0 && size == 12 {
					cbID := binary.LittleEndian.Uint32(buf[8:12])
					var pDone []byte
					pDone = binary.LittleEndian.AppendUint32(pDone, 1)
					_, _ = unix.Write(serverFD, buildWireMsg(cbID, 0, pDone))
				}
				buf = buf[size:]
			}
			select {
			case <-stopSrv:
				return
			default:
			}
		}
	}()

	nestedOK := false
	concurrentDone := make(chan error, 1)
	reg.SetListener(core.RegistryListener{
		GlobalRemove: func(name uint32) {
			// Launch a concurrent Roundtrip from another goroutine while we
			// perform a reentrant Roundtrip on the owning callback goroutine.
			go func() {
				concurrentDone <- conn.Roundtrip()
			}()
			time.Sleep(10 * time.Millisecond)
			if err := conn.Roundtrip(); err != nil {
				t.Errorf("reentrant Roundtrip failed: %v", err)
				return
			}
			nestedOK = true
		},
	})

	var pRem []byte
	pRem = binary.LittleEndian.AppendUint32(pRem, 42)
	sendRaw(t, serverFD, buildWireMsg(reg.ID(), 1, pRem))

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if !nestedOK {
		t.Fatalf("reentrant Roundtrip did not succeed")
	}
	select {
	case err := <-concurrentDone:
		if err != nil {
			t.Fatalf("concurrent Roundtrip failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("concurrent Roundtrip deadlocked after reentrant callback")
	}
	close(stopSrv)
	_ = conn.Close()
	<-srvDone
}

// TestWireReadEventsBoundedPass verifies finding #42:
// a single ReadEvents pass reads a bounded amount of data and returns so
// callers can dispatch or close between batches, while draining all events
// across passes loses nothing.
func TestWireReadEventsBoundedPass(t *testing.T) {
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

	reg, _ := core.DisplayFromObject(conn.Display()).GetRegistry()
	count := 0
	reg.SetListener(core.RegistryListener{
		GlobalRemove: func(uint32) { count++ },
	})

	// 50,000 * 12 bytes = 600 KiB (> 256 KiB single-pass cap).
	const totalEvents = 50000
	var msg [12]byte
	binary.LittleEndian.PutUint32(msg[0:4], reg.ID())
	binary.LittleEndian.PutUint32(msg[4:8], (12<<16)|1)
	binary.LittleEndian.PutUint32(msg[8:12], 7)
	chunk := bytes.Repeat(msg[:], 1000) // 12 KiB per write

	writerDone := make(chan error, 1)
	go func() {
		for i := 0; i < totalEvents/1000; i++ {
			for off := 0; off < len(chunk); {
				n, werr := unix.Write(serverFD, chunk[off:])
				if werr != nil {
					writerDone <- werr
					return
				}
				off += n
			}
		}
		writerDone <- nil
	}()

	// Wait until socket has buffered data, then run one ReadEvents + DispatchPending pass.
	pfd := [1]unix.PollFd{{Fd: int32(conn.DisplayFD()), Events: unix.POLLIN}}
	_, _ = unix.Poll(pfd[:], 2000)

	passes := 0
	for count < totalEvents {
		if err := conn.ReadEvents(); err != nil {
			t.Fatalf("ReadEvents pass %d: %v", passes, err)
		}
		if err := conn.DispatchPending(); err != nil {
			t.Fatalf("DispatchPending pass %d: %v", passes, err)
		}
		passes++
		if count < totalEvents {
			_, _ = unix.Poll(pfd[:], 2000)
		}
	}
	if err := <-writerDone; err != nil {
		t.Fatalf("writer error: %v", err)
	}
	if passes < 2 {
		t.Fatalf("expected 600 KiB burst to take multiple bounded ReadEvents passes, took %d", passes)
	}
	if count != totalEvents {
		t.Fatalf("received %d events, want %d", count, totalEvents)
	}
}
