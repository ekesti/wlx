//go:build linux

package shm_test

import (
	"os"
	"testing"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/shm"
	"github.com/ekesti/wlx/wire"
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
	if err := surf.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	ring.MarkCommitted(buf)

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
}
