//go:build linux

package shm_test

import (
	"errors"
	"image"
	"os"
	"testing"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/shm"
	"github.com/ekesti/wlx/wire"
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
