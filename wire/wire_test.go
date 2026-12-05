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
	"testing"
	"time"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"github.com/ekesti/wlx/proto/xdg"
	"github.com/ekesti/wlx/wire"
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
	binary.LittleEndian.PutUint32(bad[4:8], (4<<16)|0)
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
		name string
		raw  []byte
		fd   bool
	}{
		{"size_too_small", []byte{1, 0, 0, 0, 0, 0, 4, 0}, false},
		{"size_unaligned", []byte{1, 0, 0, 0, 0, 0, 10, 0, 0, 0}, false},
		{"unknown_object", buildWireMsg(999, 0, nil), false},
		{"bad_opcode", buildWireMsg(2, 99, nil), false},
		{"truncated_string", buildWireMsg(2, 0, []byte{1, 0, 0, 0, 20, 0, 0, 0, 'a', 'b', 'c', 0}), false},
		{"missing_nul_string", buildWireMsg(2, 0, []byte{1, 0, 0, 0, 4, 0, 0, 0, 'a', 'b', 'c', 'd', 1, 0, 0, 0}), false},
		{"trailing_garbage", buildWireMsg(2, 1, []byte{1, 0, 0, 0, 2, 0, 0, 0}), false},
		{"invalid_server_new_id", buildWireMsg(3, 0, []byte{5, 0, 0, 0}), false},
		{"missing_fd", buildWireMsg(4, 0, []byte{1, 0, 0, 0, 4, 0, 0, 0}), false},
		{"truncated_after_fd", buildWireMsg(4, 0, []byte{1, 0, 0, 0}), true},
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
		_ = conn.ReadEvents()
		if err := conn.DispatchPending(); err == nil {
			t.Errorf("case %q: expected decode/framing error, got nil", tc.name)
		}
		_ = conn.Close()
		_ = unix.Close(fds[1])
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
