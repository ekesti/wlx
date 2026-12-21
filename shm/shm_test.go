//go:build linux

package shm_test

import (
	"encoding/binary"
	"errors"
	"image"
	"os"
	"testing"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/shm"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
)

func TestShmRingLiveWire(t *testing.T) {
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

	var compName, shmName uint32
	reg.SetListener(core.RegistryListener{
		Global: func(name uint32, iface string, version uint32) {
			switch iface {
			case core.CompositorInterface.Name:
				compName = name
			case core.ShmInterface.Name:
				shmName = name
			}
		},
	})
	if err := conn.Roundtrip(); err != nil {
		t.Fatalf("Roundtrip: %v", err)
	}
	if compName == 0 || shmName == 0 {
		t.Fatalf("missing wl_compositor (%d) or wl_shm (%d)", compName, shmName)
	}

	compObj, err := reg.Bind(compName, &core.CompositorInterface, 4)
	if err != nil {
		t.Fatalf("Bind compositor: %v", err)
	}
	shmObj, err := reg.Bind(shmName, &core.ShmInterface, 1)
	if err != nil {
		t.Fatalf("Bind shm: %v", err)
	}

	comp := core.CompositorFromObject(compObj)
	wlShm := core.ShmFromObject(shmObj)

	surf, err := comp.CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface: %v", err)
	}
	defer surf.Destroy()

	ring := shm.NewRing(wlShm, 2)
	defer ring.Close()

	buf, err := ring.Acquire(64, 64, core.ShmFormatArgb8888)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	pix := buf.Pixels()
	if len(pix) != 64*64*4 {
		t.Fatalf("unexpected pixel buffer len %d", len(pix))
	}
	// Fill solid blue-ish pixel.
	for i := 0; i < len(pix); i += 4 {
		pix[i+0] = 0xFF
		pix[i+1] = 0x40
		pix[i+2] = 0x20
		pix[i+3] = 0xFF
	}

	if err := surf.Attach(buf.WL, 0, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if err := surf.DamageBuffer(0, 0, 64, 64); err != nil {
		t.Fatalf("DamageBuffer: %v", err)
	}
	ring.MarkCommitted(buf)
	if err := surf.Commit(); err != nil {
		ring.Cancel(buf)
		t.Fatalf("Commit: %v", err)
	}

	// Acquire second slot while first is committed, then resize to trigger retirement.
	buf2, err := ring.Acquire(64, 64, core.ShmFormatArgb8888)
	if err != nil || buf2 == nil || buf2 == buf {
		t.Fatalf("expected distinct second buffer slot, got buf2=%v err=%v", buf2, err)
	}
	buf3, err := ring.Acquire(128, 128, core.ShmFormatArgb8888)
	if err != nil || buf3 == nil || buf3.Width != 128 {
		t.Fatalf("resize acquire failed: buf3=%v err=%v", buf3, err)
	}

	if err := conn.Roundtrip(); err != nil {
		t.Fatalf("final Roundtrip: %v", err)
	}
}

func TestShmOverflowBounds(t *testing.T) {
	if _, err := shm.NewPool(core.Shm{}, 1<<31); err == nil {
		t.Fatalf("expected NewPool to reject size > MaxInt32")
	}
	ring := shm.NewRing(core.Shm{}, 2)
	if _, err := ring.Acquire(1<<20, 1<<20, core.ShmFormatArgb8888); err == nil {
		t.Fatalf("expected Ring.Acquire to reject overflowing dimensions")
	}
	if _, err := ring.Acquire(64, 64, core.ShmFormatNv12); !errors.Is(err, wlx.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for planar NV12 format, got %v", err)
	}
}

func TestShmRingReservationAndFormatBPP(t *testing.T) {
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
	shmObj, _ := reg.Bind(1, &core.ShmInterface, 1)
	wlShm := core.ShmFromObject(shmObj)

	ring := shm.NewRing(wlShm, 1)

	// 8-bpp HDR format must compute stride = width * 8 (not width * 4).
	b1, err := ring.Acquire(17, 10, core.ShmFormatAbgr16161616f)
	if err != nil || b1 == nil {
		t.Fatalf("Acquire 16f: b1=%v err=%v", b1, err)
	}
	if b1.Stride != 17*8 || len(b1.Pixels()) != 17*8*10 {
		t.Fatalf("unexpected 16f layout: stride=%d pixels=%d", b1.Stride, len(b1.Pixels()))
	}

	// Slot is reserved while inUse, so a second Acquire with maxSlots=1 returns nil.
	bDup, err := ring.Acquire(17, 10, core.ShmFormatAbgr16161616f)
	if err != nil || bDup != nil {
		t.Fatalf("expected nil while only slot is inUse, got bDup=%v err=%v", bDup, err)
	}

	// A resize while b1 is still inUse must NOT unmap b1 until Cancel.
	b2, err := ring.Acquire(32, 32, core.ShmFormatArgb8888)
	if err != nil || b2 == nil {
		t.Fatalf("resize Acquire: b2=%v err=%v", b2, err)
	}
	if pix := b1.Pixels(); len(pix) == 0 {
		t.Fatalf("inUse buffer b1 was prematurely destroyed during resize")
	} else {
		pix[0] = 0xAA // must remain safely writable until Cancel
	}
	ring.Cancel(b1)
	if b1.Pixels() != nil {
		t.Fatalf("retired buffer b1 should be destroyed once cancelled")
	}
	// Closing the ring while b2 is still inUse must keep b2 mapped until Cancel.
	ring.Close()
	if pix := b2.Pixels(); len(pix) == 0 {
		t.Fatalf("inUse buffer b2 was unmapped by Ring.Close before Cancel")
	} else {
		pix[0] = 0x55
	}
	ring.Cancel(b2)
	if b2.Pixels() != nil {
		t.Fatalf("closed ring buffer b2 should be destroyed once cancelled")
	}
	if _, err := ring.Acquire(16, 16, core.ShmFormatArgb8888); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("Acquire after Close = %v, want ErrDestroyed", err)
	}
}

func TestShmRingPresentOffset(t *testing.T) {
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
	compObj, _ := reg.Bind(1, &core.CompositorInterface, 5)
	shmObj, _ := reg.Bind(2, &core.ShmInterface, 1)
	comp := core.CompositorFromObject(compObj)
	surf, err := comp.CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface: %v", err)
	}

	ring := shm.NewRing(core.ShmFromObject(shmObj), 2)
	defer ring.Close()

	// Tight stride full damage (slot 1, ARGB8888).
	pix := make([]byte, 8*4*4)
	if err := ring.Present(surf, pix, 8*4, 8, 4, false, nil); err != nil {
		t.Fatalf("Present tight: %v", err)
	}
	// Non-tight stride + offset + damage rects (slot 2, ARGB8888).
	strided := make([]byte, (8*4+16)*4)
	if err := ring.PresentOffset(surf, strided, 8*4+16, 8, 4, -2, -3, false, []image.Rectangle{
		image.Rect(0, 0, 4, 4),
		{},
	}); err != nil {
		t.Fatalf("PresentOffset strided: %v", err)
	}
	// Both ARGB8888 slots are now committed/busy -> next Present must return ErrBusy.
	if err := ring.Present(surf, pix, 8*4, 8, 4, false, nil); !errors.Is(err, shm.ErrBusy) {
		t.Fatalf("Present when all slots busy = %v, want ErrBusy", err)
	}
	// Truncated pixel slice must be rejected before acquiring a slot.
	if err := ring.Present(surf, pix[:8], 8*4, 8, 4, false, nil); err == nil || errors.Is(err, shm.ErrBusy) {
		t.Fatalf("Present with truncated pix = %v, want validation error", err)
	}
	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

type stubTransport struct {
	nextID    uint32
	failIface string
	failOp    uint16
	failErr   error
	calls     []stubCall
}

type stubCall struct {
	iface  string
	opcode uint16
	objID  uint32
}

func newStubTransport() *stubTransport {
	return &stubTransport{nextID: 1}
}

func (s *stubTransport) newObject(iface *wlx.InterfaceDesc, ver uint32) wlx.Object {
	s.nextID++
	return wlx.NewObject(s, iface, s.nextID, ver, 0, uint64(s.nextID))
}

func (s *stubTransport) BackendName() string                        { return "stub" }
func (s *stubTransport) Display() wlx.Object                        { return wlx.Object{} }
func (s *stubTransport) DisplayFD() int                             { return -1 }
func (s *stubTransport) MaxVersion(iface *wlx.InterfaceDesc) uint32 { return iface.Version }
func (s *stubTransport) SetHandler(wlx.Object, wlx.EventHandler)    {}
func (s *stubTransport) DestroyProxy(wlx.Object)                    {}
func (s *stubTransport) Flush() error                               { return nil }
func (s *stubTransport) TryFlush() error                            { return nil }
func (s *stubTransport) Roundtrip() error                           { return nil }
func (s *stubTransport) PrepareRead() (bool, error)                 { return true, nil }
func (s *stubTransport) ReadEvents() error                          { return nil }
func (s *stubTransport) CancelRead()                                {}
func (s *stubTransport) DispatchPending() error                     { return nil }
func (s *stubTransport) Err() error                                 { return nil }
func (s *stubTransport) Close() error                               { return nil }

func (s *stubTransport) Marshal(obj wlx.Object, opcode uint16, newIface *wlx.InterfaceDesc, newVersion uint32, _ []wlx.Arg) (wlx.Object, error) {
	ifaceName := ""
	if obj.Interface() != nil {
		ifaceName = obj.Interface().Name
	}
	s.calls = append(s.calls, stubCall{iface: ifaceName, opcode: opcode, objID: obj.ID()})
	if s.failErr != nil && ifaceName == s.failIface && opcode == s.failOp {
		return wlx.Object{}, s.failErr
	}
	if newIface != nil {
		s.nextID++
		return wlx.NewObject(s, newIface, s.nextID, newVersion, 0, uint64(s.nextID)), nil
	}
	return wlx.Object{}, nil
}

func TestShmPoolSealedAgainstShrinkAndGrowable(t *testing.T) {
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
	reg, err := disp.GetRegistry()
	if err != nil {
		t.Fatalf("GetRegistry: %v", err)
	}
	shmObj, err := reg.Bind(1, &core.ShmInterface, 1)
	if err != nil {
		t.Fatalf("Bind shm: %v", err)
	}
	wlShm := core.ShmFromObject(shmObj)

	pool, err := shm.NewPool(wlShm, 4096)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	if err := conn.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Read the queued messages and extract the memfd transmitted via wl_shm.create_pool.
	buf := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(4*8))
	_, oobn, _, _, err := unix.Recvmsg(serverFD, buf, oob, 0)
	if err != nil {
		t.Fatalf("Recvmsg: %v", err)
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		t.Fatalf("ParseSocketControlMessage: %v", err)
	}
	var gotFDs []int
	for _, m := range msgs {
		rfds, err := unix.ParseUnixRights(&m)
		if err != nil {
			t.Fatalf("ParseUnixRights: %v", err)
		}
		gotFDs = append(gotFDs, rfds...)
	}
	if len(gotFDs) != 1 {
		t.Fatalf("expected 1 memfd from wl_shm.create_pool, got %d", len(gotFDs))
	}
	peerFD := gotFDs[0]
	defer unix.Close(peerFD)

	seals, err := unix.FcntlInt(uintptr(peerFD), unix.F_GET_SEALS, 0)
	if err != nil {
		t.Fatalf("F_GET_SEALS: %v", err)
	}
	if seals&unix.F_SEAL_SHRINK == 0 {
		t.Fatalf("expected F_SEAL_SHRINK on shared memfd, got seals=%#x", seals)
	}

	// A peer attempting to shrink the received memfd must be rejected with EPERM.
	if err := unix.Ftruncate(peerFD, 1024); !errors.Is(err, unix.EPERM) {
		t.Fatalf("peer Ftruncate shrink = %v, want EPERM", err)
	}

	// Growing the pool via Pool.Resize must still succeed with F_SEAL_SHRINK installed.
	if err := pool.Resize(8192); err != nil {
		t.Fatalf("Pool.Resize grow: %v", err)
	}
	if pool.Size() != 8192 || len(pool.Bytes()) != 8192 {
		t.Fatalf("Pool size after grow = %d (len %d), want 8192", pool.Size(), len(pool.Bytes()))
	}
	pool.Bytes()[8191] = 0xAB
}

func TestShmPoolResizeRollbackOnProtocolFailure(t *testing.T) {
	stub := newStubTransport()
	wlShm := core.ShmFromObject(stub.newObject(&core.ShmInterface, 1))

	pool, err := shm.NewPool(wlShm, 4096)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	pool.Bytes()[0] = 0x11
	pool.Bytes()[4095] = 0x22

	// Inject failure on wl_shm_pool.resize (opcode 2).
	resizeErr := errors.New("injected resize failure")
	stub.failIface = core.ShmPoolInterface.Name
	stub.failOp = 2
	stub.failErr = resizeErr

	if err := pool.Resize(8192); !errors.Is(err, resizeErr) {
		t.Fatalf("Pool.Resize error = %v, want %v", err, resizeErr)
	}

	// Published size and mapping must remain at the old 4096 bytes.
	if pool.Size() != 4096 || len(pool.Bytes()) != 4096 {
		t.Fatalf("Pool size after failed resize = %d (len %d), want 4096", pool.Size(), len(pool.Bytes()))
	}
	if pool.Bytes()[0] != 0x11 || pool.Bytes()[4095] != 0x22 {
		t.Fatalf("existing pool memory corrupted after failed resize")
	}

	// Retrying Resize(6144) (smaller than the earlier failed 8192 growth) must
	// not hit EPERM from F_SEAL_SHRINK, and must issue wl_shm_pool.resize again.
	stub.failErr = nil
	if err := pool.Resize(6144); err != nil {
		t.Fatalf("Pool.Resize(6144) retry: %v", err)
	}
	if pool.Size() != 6144 || len(pool.Bytes()) != 6144 {
		t.Fatalf("Pool size after 6144 retry = %d, want 6144", pool.Size())
	}
	if err := pool.Resize(8192); err != nil {
		t.Fatalf("Pool.Resize(8192) retry: %v", err)
	}
	if pool.Size() != 8192 || len(pool.Bytes()) != 8192 {
		t.Fatalf("Pool size after 8192 retry = %d, want 8192", pool.Size())
	}
	if pool.Bytes()[0] != 0x11 || pool.Bytes()[4095] != 0x22 {
		t.Fatalf("existing pool bytes lost after resize")
	}

	// Closed pool must reject Resize with ErrDestroyed.
	_ = pool.Close()
	if err := pool.Resize(16384); !errors.Is(err, wlx.ErrDestroyed) {
		t.Fatalf("Resize after Close = %v, want ErrDestroyed", err)
	}
}

func TestShmRingRetiredSlotBudgetAndBackpressure(t *testing.T) {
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
	shmObj, _ := reg.Bind(2, &core.ShmInterface, 1)
	surf, err := core.CompositorFromObject(compObj).CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface: %v", err)
	}

	ring := shm.NewRing(core.ShmFromObject(shmObj), 2)
	defer ring.Close()

	releasedCount := 0
	ring.SetOnRelease(func() { releasedCount++ })

	// Commit 2 buffers at 16x16 (active=2, retired=0, total=2).
	b1, err := ring.Acquire(16, 16, core.ShmFormatArgb8888)
	if err != nil || b1 == nil {
		t.Fatalf("Acquire 1: b1=%v err=%v", b1, err)
	}
	ring.MarkCommitted(b1)
	b2, err := ring.Acquire(16, 16, core.ShmFormatArgb8888)
	if err != nil || b2 == nil {
		t.Fatalf("Acquire 2: b2=%v err=%v", b2, err)
	}
	ring.MarkCommitted(b2)

	// Single resize to 32x32 still allows double-buffering (retired=2, active=2, total=4).
	pix32 := make([]byte, 32*32*4)
	if err := ring.Present(surf, pix32, 32*4, 32, 32, false, nil); err != nil {
		t.Fatalf("Present 32x32 #1: %v", err)
	}
	if err := ring.Present(surf, pix32, 32*4, 32, 32, false, nil); err != nil {
		t.Fatalf("Present 32x32 #2: %v", err)
	}

	// Rapid further resizes while all 4 buffers remain unreleased must hit the
	// total live slot budget and return ErrBusy instead of allocating unboundedly.
	for _, dim := range []int{40, 48, 56, 64} {
		pix := make([]byte, dim*dim*4)
		if err := ring.Present(surf, pix, dim*4, dim, dim, false, nil); !errors.Is(err, shm.ErrBusy) {
			t.Fatalf("rapid resize %dx%d with unreleased buffers = %v, want ErrBusy", dim, dim, err)
		}
	}

	// Deliver wl_buffer.release (opcode 0) for retired buffer b1.
	var msg []byte
	msg = binary.LittleEndian.AppendUint32(msg, b1.WL.ID())
	msg = binary.LittleEndian.AppendUint32(msg, 8<<16)
	if _, err := unix.Write(serverFD, msg); err != nil {
		t.Fatalf("write release: %v", err)
	}
	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if releasedCount != 1 {
		t.Fatalf("onRelease count = %d, want 1", releasedCount)
	}
	if b1.Pixels() != nil {
		t.Fatalf("retired buffer b1 was not destroyed on release")
	}

	// Releasing one retired slot frees budget for the latest resize frame.
	pix64 := make([]byte, 64*64*4)
	if err := ring.Present(surf, pix64, 64*4, 64, 64, false, nil); err != nil {
		t.Fatalf("Present 64x64 after retired release: %v", err)
	}
}

func TestShmRingPresentOffsetPropagatesErrorsAndReleasesSlot(t *testing.T) {
	cases := []struct {
		name    string
		surfVer uint32
		offX    int
		offY    int
		damage  []image.Rectangle
		failOp  uint16 // wl_surface request opcode to fail
	}{
		{name: "attach", surfVer: 5, failOp: 1},
		{name: "offset_v5", surfVer: 5, offX: 4, offY: -2, failOp: 10},
		{name: "damage_buffer_full", surfVer: 4, failOp: 9},
		{name: "damage_buffer_rect", surfVer: 4, damage: []image.Rectangle{image.Rect(0, 0, 4, 4)}, failOp: 9},
		{name: "damage_v3", surfVer: 3, failOp: 2},
		{name: "commit", surfVer: 5, failOp: 6},
	}

	pix := make([]byte, 8*4*4)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStubTransport()
			wlShm := core.ShmFromObject(stub.newObject(&core.ShmInterface, 1))
			surf := core.SurfaceFromObject(stub.newObject(&core.SurfaceInterface, tc.surfVer))
			ring := shm.NewRing(wlShm, 1) // 1 slot: any leaked busy/inUse breaks the retry immediately
			defer ring.Close()

			injected := errors.New("injected " + tc.name + " error")
			stub.failIface = core.SurfaceInterface.Name
			stub.failOp = tc.failOp
			stub.failErr = injected
			stub.calls = nil

			err := ring.PresentOffset(surf, pix, 8*4, 8, 4, tc.offX, tc.offY, false, tc.damage)
			if !errors.Is(err, injected) {
				t.Fatalf("PresentOffset error = %v, want %v", err, injected)
			}

			// If a pre-commit request failed, wl_surface.commit (opcode 6) must not have been sent.
			if tc.failOp != 6 {
				for _, c := range stub.calls {
					if c.iface == core.SurfaceInterface.Name && c.opcode == 6 {
						t.Fatalf("wl_surface.commit was called despite earlier %s failure", tc.name)
					}
				}
			}

			// Clear failure: the single slot must have been un-marked and be reusable right away.
			stub.failErr = nil
			if err := ring.PresentOffset(surf, pix, 8*4, 8, 4, tc.offX, tc.offY, false, tc.damage); err != nil {
				t.Fatalf("retry PresentOffset after %s failure = %v, want nil (slot leaked busy?)", tc.name, err)
			}
		})
	}
}

func TestShmRingPresentForeignConnectionSurfaceDoesNotLeakSlot(t *testing.T) {
	makeConn := func() (wlx.Transport, int) {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Socketpair: %v", err)
		}
		conn, err := wire.ConnectFD(fds[0])
		if err != nil {
			_ = unix.Close(fds[1])
			t.Fatalf("ConnectFD: %v", err)
		}
		return conn, fds[1]
	}

	connA, srvA := makeConn()
	defer connA.Close()
	defer unix.Close(srvA)
	connB, srvB := makeConn()
	defer connB.Close()
	defer unix.Close(srvB)

	regA, _ := core.DisplayFromObject(connA.Display()).GetRegistry()
	compAObj, _ := regA.Bind(1, &core.CompositorInterface, 4)
	surfA, err := core.CompositorFromObject(compAObj).CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface A: %v", err)
	}

	regB, _ := core.DisplayFromObject(connB.Display()).GetRegistry()
	compBObj, _ := regB.Bind(1, &core.CompositorInterface, 4)
	shmBObj, _ := regB.Bind(2, &core.ShmInterface, 1)
	surfB, err := core.CompositorFromObject(compBObj).CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface B: %v", err)
	}

	ring := shm.NewRing(core.ShmFromObject(shmBObj), 1)
	defer ring.Close()

	pix := make([]byte, 8*4*4)
	// Presenting connB's SHM ring onto connA's surface must fail Attach and
	// release the slot so connB's own surface can immediately use it.
	if err := ring.Present(surfA, pix, 8*4, 8, 4, false, nil); err == nil {
		t.Fatalf("expected error presenting foreign buffer onto another connection's surface")
	}
	if err := ring.Present(surfB, pix, 8*4, 8, 4, false, nil); err != nil {
		t.Fatalf("Present on owning connection after failed foreign attach = %v, want nil", err)
	}
}
