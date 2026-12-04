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
	buf := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(128*4))
	for len(gotFDs) < count {
		n, oobn, _, _, rerr := unix.Recvmsg(serverFD, buf, oob, unix.MSG_CMSG_CLOEXEC)
		if rerr != nil {
			t.Fatalf("server recvmsg: %v", rerr)
		}
		if oobn > 0 {
			scms, _ := unix.ParseSocketControlMessage(oob[:oobn])
			for _, scm := range scms {
				if r, perr := unix.ParseUnixRights(&scm); perr == nil {
					gotFDs = append(gotFDs, r...)
				}
			}
		}
		if n == 0 && oobn == 0 {
			break
		}
	}
	if err := <-flushErr; err != nil {
		t.Fatalf("Flush: %v", err)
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
