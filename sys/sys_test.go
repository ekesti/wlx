//go:build linux && (amd64 || arm64)

package sys

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"
	"unsafe"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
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

func makeMemFD(t *testing.T, content string) int {
	t.Helper()
	fd, err := unix.MemfdCreate("wlx-sys-test", unix.MFD_CLOEXEC)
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

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("cannot read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func countConnProxies(c *Conn) int {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	n := 0
	for _, pe := range proxyMap {
		if pe.conn == c {
			n++
		}
	}
	return n
}

func drainNonBlock(fd int) []byte {
	_ = unix.SetNonblock(fd, true)
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, err := unix.Read(fd, buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if n <= 0 || err != nil {
			break
		}
	}
	return out
}

func hasWireRequest(raw []byte, wantObjID uint32, wantOpcode uint16) bool {
	for off := 0; off+8 <= len(raw); {
		objID := binary.LittleEndian.Uint32(raw[off : off+4])
		word1 := binary.LittleEndian.Uint32(raw[off+4 : off+8])
		size := int(word1 >> 16)
		op := uint16(word1 & 0xFFFF)
		if size < 8 || off+size > len(raw) {
			break
		}
		if objID == wantObjID && op == wantOpcode {
			return true
		}
		off += size
	}
	return false
}

// TestSysConnectFDNoDoubleCloseOnFailure verifies finding #31:
// wl_display_connect_to_fd owns and closes fd even when it returns NULL, so
// ConnectFD must not close fd a second time (which would close a reused FD).
func TestSysConnectFDNoDoubleCloseOnFailure(t *testing.T) {
	if err := ensureLibWayland(); err != nil {
		t.Skipf("libwayland-client unavailable: %v", err)
	}

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])

	orig := wlDisplayConnectToFD
	var reclaimedFD = -1
	wlDisplayConnectToFD = func(fd int32) uintptr {
		// Simulate libwayland closing fd on failure, followed immediately by
		// another open() reusing that exact FD slot.
		_ = unix.Close(int(fd))
		r, merr := unix.MemfdCreate("reused-slot", unix.MFD_CLOEXEC)
		if merr == nil {
			reclaimedFD = r
		}
		return 0
	}
	defer func() {
		wlDisplayConnectToFD = orig
		if reclaimedFD >= 0 {
			_ = unix.Close(reclaimedFD)
		}
	}()

	if conn, err := ConnectFD(fds[0]); err == nil || conn != nil {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatalf("expected ConnectFD failure, got conn=%v err=%v", conn, err)
	}
	if reclaimedFD != fds[0] {
		t.Fatalf("expected reclaimedFD=%d to reuse closed slot %d", reclaimedFD, fds[0])
	}
	if _, err := unix.FcntlInt(uintptr(reclaimedFD), unix.F_GETFD, 0); err != nil {
		t.Fatalf("ConnectFD double-closed reused FD %d: F_GETFD=%v", reclaimedFD, err)
	}
}

// TestSysUnpairedReadEventsAndCancelRead verifies finding #36:
// unpaired ReadEvents returns an error and unpaired CancelRead is a safe no-op
// without decrementing libwayland's internal reader_count.
func TestSysUnpairedReadEventsAndCancelRead(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])

	conn, err := ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	// Unpaired CancelRead calls must be safe no-ops.
	conn.CancelRead()
	conn.CancelRead()

	// Unpaired ReadEvents must fail without calling wl_display_read_events.
	if err := conn.ReadEvents(); err == nil {
		t.Fatalf("expected error for ReadEvents without PrepareRead, got nil")
	}

	// Subsequent properly paired PrepareRead -> ReadEvents -> DispatchPending must work cleanly.
	disp := core.DisplayFromObject(conn.Display())
	cb, err := disp.Sync()
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	done := false
	cb.SetListener(core.CallbackListener{
		Done: func(uint32) { done = true },
	})
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	var p []byte
	p = binary.LittleEndian.AppendUint32(p, 7)
	sendRaw(t, fds[1], buildWireMsg(cb.ID(), 0, p))

	ready, err := conn.PrepareRead()
	if err != nil || !ready {
		t.Fatalf("PrepareRead: ready=%v err=%v", ready, err)
	}
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	// A second ReadEvents or CancelRead after consuming PrepareRead must also be guarded.
	if err := conn.ReadEvents(); err == nil {
		t.Fatalf("expected error for second ReadEvents without PrepareRead")
	}
	conn.CancelRead()

	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if !done {
		t.Fatalf("callback did not fire after unpaired ReadEvents/CancelRead recovery")
	}
}

// TestSysForeignBackendObjectRejected verifies finding #35:
// passing a wire-backend Object (RawPtr == 0, IsZero == false) as a nullable
// object argument to sys.Conn.Marshal must fail instead of encoding NULL.
func TestSysForeignBackendObjectRejected(t *testing.T) {
	sysFDs, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair sys: %v", err)
	}
	defer unix.Close(sysFDs[1])
	sysConn, err := ConnectFD(sysFDs[0])
	if err != nil {
		t.Fatalf("sys.ConnectFD: %v", err)
	}
	defer sysConn.Close()

	wireFDs, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair wire: %v", err)
	}
	defer unix.Close(wireFDs[1])
	wireConn, err := wire.ConnectFD(wireFDs[0])
	if err != nil {
		t.Fatalf("wire.ConnectFD: %v", err)
	}
	defer wireConn.Close()

	// Create a wl_surface on sysConn.
	sysReg, err := core.DisplayFromObject(sysConn.Display()).GetRegistry()
	if err != nil {
		t.Fatalf("sys GetRegistry: %v", err)
	}
	compObj, err := sysReg.Bind(1, &core.CompositorInterface, min(4, sysConn.MaxVersion(&core.CompositorInterface)))
	if err != nil {
		t.Fatalf("sys Bind compositor: %v", err)
	}
	sysSurf, err := core.CompositorFromObject(compObj).CreateSurface()
	if err != nil {
		t.Fatalf("sys CreateSurface: %v", err)
	}

	// Create a live object on wireConn (RawPtr() == 0, ID() != 0, IsZero() == false).
	wireReg, err := core.DisplayFromObject(wireConn.Display()).GetRegistry()
	if err != nil {
		t.Fatalf("wire GetRegistry: %v", err)
	}
	wireBufObj, err := wireReg.Bind(2, &core.BufferInterface, 1)
	if err != nil {
		t.Fatalf("wire Bind buffer: %v", err)
	}
	if wireBufObj.RawPtr() != 0 || wireBufObj.IsZero() {
		t.Fatalf("unexpected wire object shape: raw=%#x zero=%v", wireBufObj.RawPtr(), wireBufObj.IsZero())
	}

	// Passing wireBufObj into nullable wl_surface.attach(?o) MUST fail, NOT marshal NULL.
	if err := sysSurf.Attach(core.BufferFromObject(wireBufObj), 0, 0); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("sysSurf.Attach(wire buffer) = %v, want ErrDestroyed", err)
	}

	// Actual zero Object MUST still be accepted for nullable ?o.
	if err := sysSurf.Attach(core.Buffer{}, 0, 0); err != nil {
		t.Fatalf("sysSurf.Attach(zero) = %v, want nil", err)
	}
}

// TestSysTypedChildConstructorVersionClamping verifies finding #34:
// typed core child constructors clamp to the loaded libwayland child interface
// version instead of failing on older libwayland (1.21-1.24), while explicit
// wl_registry.bind still rejects versions exceeding the loaded C interface.
func TestSysTypedChildConstructorVersionClamping(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])

	conn, err := ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	reg, err := core.DisplayFromObject(conn.Display()).GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}

	compVer := min(uint32(6), conn.MaxVersion(&core.CompositorInterface))
	compObj, err := reg.Bind(1, &core.CompositorInterface, compVer)
	if err != nil {
		t.Fatalf("Bind compositor v%d: %v", compVer, err)
	}
	comp := core.CompositorFromObject(compObj)
	region, err := comp.CreateRegion()
	if err != nil {
		t.Fatalf("CreateRegion on v%d compositor failed: %v", compVer, err)
	}
	if err := region.Destroy(); err != nil {
		t.Fatalf("region.Destroy: %v", err)
	}

	shmVer := min(uint32(2), conn.MaxVersion(&core.ShmInterface))
	shmObj, err := reg.Bind(2, &core.ShmInterface, shmVer)
	if err != nil {
		t.Fatalf("Bind shm v%d: %v", shmVer, err)
	}
	mfd := makeMemFD(t, "12345678")
	pool, err := core.ShmFromObject(shmObj).CreatePool(mfd, 8)
	_ = unix.Close(mfd)
	if err != nil {
		t.Fatalf("CreatePool on v%d shm failed: %v", shmVer, err)
	}
	if err := pool.Destroy(); err != nil {
		t.Fatalf("pool.Destroy: %v", err)
	}

	// Simulate older libwayland where generated child core interface has Version > loaded C version:
	// wl_callback_interface in libwayland always has C version == 1.
	bumpedCallback := wlx.InterfaceDesc{
		Name:    "wl_callback",
		Version: 7, // simulates RegionInterface.Version(7) > libwayland 1.22 wl_region(1)
		IsCore:  true,
		Events:  core.CallbackInterface.Events,
	}
	bumpedSurface := wlx.InterfaceDesc{
		Name:     "wl_surface",
		Version:  core.SurfaceInterface.Version,
		IsCore:   true,
		Requests: append([]wlx.MsgDesc(nil), core.SurfaceInterface.Requests...),
		Events:   core.SurfaceInterface.Events,
	}
	bumpedSurface.Requests[3] = wlx.MsgDesc{
		Name:      "frame",
		Signature: "n",
		Types:     []*wlx.InterfaceDesc{&bumpedCallback},
	}

	surf, err := comp.CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface: %v", err)
	}
	// Wrap the same live proxy with bumpedSurface desc to exercise typed child creation.
	bumpedSurfObj := wlx.NewObject(conn, &bumpedSurface, surf.ID(), compVer, surf.RawPtr(), surf.Gen())
	args := [1]wlx.Arg{wlx.NewIDArg()}
	child, err := conn.Marshal(bumpedSurfObj, 3, &bumpedCallback, compVer, args[:])
	if err != nil {
		t.Fatalf("typed child constructor with generated Version(7) > C version(1) failed: %v", err)
	}
	if child.Version() != 1 {
		t.Fatalf("expected typed child version clamped to loaded C version 1, got %d", child.Version())
	}
	child.DestroyProxy()
	_ = surf.Destroy()

	// Untyped wl_registry.bind MUST still strictly reject version > loaded C version.
	if _, err := reg.Bind(3, &bumpedCallback, 2); !errors.Is(err, wlx.ErrUnsupported) {
		t.Fatalf("wl_registry.bind exceeding C core version = %v, want ErrUnsupported", err)
	}
}

// TestSysDispatcherConcurrentUnregisterAndNilHandler verifies finding #32:
//  1. Unregistered proxy during trampoline still closes FD args and destroys new_id proxies.
//  2. Nil handler and closed connection dispose both FD args and server-created new_id proxies.
func TestSysDispatcherConcurrentUnregisterAndNilHandler(t *testing.T) {
	beforeFDs := countOpenFDs(t)

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])

	conn, err := ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}

	reg, err := core.DisplayFromObject(conn.Display()).GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}
	kbObj, err := reg.Bind(1, &core.KeyboardInterface, 7)
	if err != nil {
		t.Fatalf("Bind keyboard: %v", err)
	}
	ddObj, err := reg.Bind(2, &core.DataDeviceInterface, 3)
	if err != nil {
		t.Fatalf("Bind data_device: %v", err)
	}
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	_ = drainNonBlock(fds[1])

	// 1. Nil handler on kb (FD arg) and dd (server new_id arg): both must be disposed cleanly.
	fd1 := makeMemFD(t, "NIL-HANDLER-FD")
	var pKeymap, pNew []byte
	pKeymap = binary.LittleEndian.AppendUint32(pKeymap, core.KeyboardKeymapFormatXkbV1)
	pKeymap = binary.LittleEndian.AppendUint32(pKeymap, 14)
	pNew = binary.LittleEndian.AppendUint32(pNew, 0xFF000000)
	batch := append(buildWireMsg(kbObj.ID(), 0, pKeymap), buildWireMsg(ddObj.ID(), 0, pNew)...)
	sendRaw(t, fds[1], batch, fd1)
	_ = unix.Close(fd1)

	proxiesBefore := countConnProxies(conn)
	if ready, err := conn.PrepareRead(); err != nil || !ready {
		t.Fatalf("PrepareRead 1: ready=%v err=%v", ready, err)
	}
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents 1: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending 1: %v", err)
	}
	if got := countConnProxies(conn); got != proxiesBefore {
		t.Fatalf("nil-handler new_id leaked proxyMap entry: before=%d after=%d", proxiesBefore, got)
	}
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush after nil-handler new_id: %v", err)
	}
	// wl_data_offer.destroy is opcode 2 on server ID 0xFF000000.
	wireOut := drainNonBlock(fds[1])
	if !hasWireRequest(wireOut, 0xFF000000, 2) {
		t.Fatalf("expected wl_data_offer.destroy(0xFF000000) on wire for nil-handler new_id, got %x", wireOut)
	}

	// 2. Simulate concurrent unregister racing with wlDispatcherTrampoline:
	// queue keymap(fd) and data_offer(new_id), unregister proxies from proxyMap
	// BEFORE wlDisplayDispatchPending invokes wlDispatcherTrampoline, then dispatch.
	fd2 := makeMemFD(t, "UNREG-RACE-FD")
	var pNew2 []byte
	pNew2 = binary.LittleEndian.AppendUint32(pNew2, 0xFF000001)
	batch2 := append(buildWireMsg(kbObj.ID(), 0, pKeymap), buildWireMsg(ddObj.ID(), 0, pNew2)...)
	sendRaw(t, fds[1], batch2, fd2)
	_ = unix.Close(fd2)

	if ready, err := conn.PrepareRead(); err != nil || !ready {
		t.Fatalf("PrepareRead 2: ready=%v err=%v", ready, err)
	}
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents 2: %v", err)
	}
	// Remove kbObj from proxyMap (without destroying C proxy yet) to reproduce
	// the exact race window where DestroyProxy unregistered the Go entry after
	// libwayland unlocked display->mutex.
	if !unregisterProxy(kbObj.RawPtr(), kbObj.Gen()) {
		t.Fatalf("unregisterProxy(kb) returned false")
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending 2: %v", err)
	}
	// Re-destroy the C proxy we manually unregistered for the race simulation.
	wlProxyDestroy(kbObj.RawPtr())

	// Ensure even a direct trampoline call with missing entry closes FDs via C wl_message.
	fd3 := makeMemFD(t, "DIRECT-TRAMPOLINE-FD")
	sigBytes := append([]byte("uhu"), 0)
	cMsg := cWLMessage{signature: uintptr(unsafe.Pointer(&sigBytes[0]))}
	rawArgs := [3]uint64{1, uint64(uint32(int32(fd3))), 4}
	wlDispatcherTrampoline(0, 0xdeadbeef, 0, uintptr(unsafe.Pointer(&cMsg)), uintptr(unsafe.Pointer(&rawArgs[0])))
	if _, ferr := unix.FcntlInt(uintptr(fd3), unix.F_GETFD, 0); !errors.Is(ferr, unix.EBADF) {
		_ = unix.Close(fd3)
		t.Fatalf("wlDispatcherTrampoline with missing proxyMap entry leaked fd %d (F_GETFD=%v)", fd3, ferr)
	}

	_ = conn.Close()
	_ = unix.Close(fds[1])

	if afterFDs := countOpenFDs(t); afterFDs != beforeFDs {
		t.Fatalf("FD leak detected: before=%d after=%d", beforeFDs, afterFDs)
	}
}

// TestSysQueuedNewIDDestroyedBeforeDispatch verifies finding #33:
// destroying a new_id-producing parent (wl_data_device) after libwayland has
// already read and allocated a queued server child (wl_data_offer) must retire
// the parent, drain and destroy the queued child during DispatchPending (or
// finalizeClose), and reap the parent without leaking proxies or firing callbacks.
func TestSysQueuedNewIDDestroyedBeforeDispatch(t *testing.T) {
	beforeFDs := countOpenFDs(t)

	// Sub-case A: ReadEvents -> dd.Release() -> DispatchPending().
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	conn, err := ConnectFD(fds[0])
	if err != nil {
		_ = unix.Close(fds[1])
		t.Fatalf("ConnectFD: %v", err)
	}

	reg, err := core.DisplayFromObject(conn.Display()).GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}
	ddObj, err := reg.Bind(1, &core.DataDeviceInterface, 3)
	if err != nil {
		t.Fatalf("Bind data_device: %v", err)
	}
	dd := core.DataDeviceFromObject(ddObj)
	handlerFired := false
	dd.SetListener(core.DataDeviceListener{
		DataOffer: func(core.DataOffer) {
			handlerFired = true
		},
	})
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	_ = drainNonBlock(fds[1])

	const offerID = 0xFF000000
	var pNew, pOffer []byte
	pNew = binary.LittleEndian.AppendUint32(pNew, offerID)
	pOffer = appendWireStr(pOffer, "text/plain")
	sendRaw(t, fds[1], append(buildWireMsg(dd.ID(), 0, pNew), buildWireMsg(offerID, 0, pOffer)...))

	// Read into libwayland's default_queue (allocating native wl_proxy* for offerID).
	if ready, err := conn.PrepareRead(); err != nil || !ready {
		t.Fatalf("PrepareRead: ready=%v err=%v", ready, err)
	}
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}

	// Destroy parent BEFORE DispatchPending!
	if err := dd.Release(); err != nil {
		t.Fatalf("dd.Release: %v", err)
	}
	// Immediately after Release, dd must be considered destroyed for Go callers.
	if err := dd.Release(); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("second dd.Release = %v, want ErrDestroyed", err)
	}

	// DispatchPending drains the queued data_offer, destroys offerID, and reaps dd.
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if handlerFired {
		t.Fatalf("retired data_device handler unexpectedly fired")
	}
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	wireOut := drainNonBlock(fds[1])
	if !hasWireRequest(wireOut, dd.ID(), 2) {
		t.Fatalf("expected wl_data_device.release on wire, got %x", wireOut)
	}
	if !hasWireRequest(wireOut, offerID, 2) {
		t.Fatalf("expected wl_data_offer.destroy(%#x) on wire for queued orphan child, got %x", offerID, wireOut)
	}
	// Only wl_registry should remain in proxyMap for conn (dd was reaped).
	if got := countConnProxies(conn); got != 1 {
		t.Fatalf("expected only wl_registry (1 proxy) left in proxyMap after reap, got %d", got)
	}
	_ = conn.Close()
	_ = unix.Close(fds[1])

	// Sub-case B: ReadEvents -> dd.Release() -> Close() (without DispatchPending).
	fds2, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair 2: %v", err)
	}
	conn2, err := ConnectFD(fds2[0])
	if err != nil {
		_ = unix.Close(fds2[1])
		t.Fatalf("ConnectFD 2: %v", err)
	}
	reg2, _ := core.DisplayFromObject(conn2.Display()).GetRegistry()
	ddObj2, _ := reg2.Bind(1, &core.DataDeviceInterface, 3)
	dd2 := core.DataDeviceFromObject(ddObj2)
	cb2Fired := false
	dd2.SetListener(core.DataDeviceListener{
		DataOffer: func(core.DataOffer) { cb2Fired = true },
	})
	_ = conn2.Flush()
	_ = drainNonBlock(fds2[1])

	var pNew2 []byte
	pNew2 = binary.LittleEndian.AppendUint32(pNew2, 0xFF000000)
	sendRaw(t, fds2[1], buildWireMsg(dd2.ID(), 0, pNew2))
	if ready, err := conn2.PrepareRead(); err != nil || !ready {
		t.Fatalf("PrepareRead 2: ready=%v err=%v", ready, err)
	}
	if err := conn2.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents 2: %v", err)
	}
	_ = dd2.Release()
	_ = conn2.Close()
	_ = unix.Close(fds2[1])

	if cb2Fired {
		t.Fatalf("callback fired during Close() drain")
	}
	if got := countConnProxies(conn2); got != 0 {
		t.Fatalf("expected 0 proxyMap entries after Close, got %d", got)
	}

	if afterFDs := countOpenFDs(t); afterFDs != beforeFDs {
		t.Fatalf("FD leak detected: before=%d after=%d", beforeFDs, afterFDs)
	}
}
