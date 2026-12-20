//go:build linux

package globals_test

import (
	"os"
	"testing"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/data"
	"ekesti.dev/wlx/globals"
	"ekesti.dev/wlx/output"
	"ekesti.dev/wlx/seat"
	"ekesti.dev/wlx/wire"
)

var _ globals.RemoveHandler = (*output.Manager)(nil)

func TestBindLiveCompositor(t *testing.T) {
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == "" {
		t.Skip("no live Wayland display available")
	}
	conn, err := wire.Connect(wlx.Options{})
	if err != nil {
		t.Fatalf("wire.Connect: %v", err)
	}
	defer conn.Close()

	outs := output.New(conn, output.Handler{})
	defer outs.Close()
	seats := seat.New(conn, seat.Handler{})
	dev := data.New(conn, data.Handler{})
	defer dev.Close()

	g, err := globals.Bind(conn, outs, seats, dev)
	if err != nil {
		t.Fatalf("globals.Bind: %v", err)
	}
	if g.Compositor.IsZero() || g.XdgWmBase.IsZero() || g.Shm.IsZero() {
		t.Fatalf("missing core globals: comp=%d xdg=%d shm=%d",
			g.Compositor.ID(), g.XdgWmBase.ID(), g.Shm.ID())
	}
	if len(outs.List()) == 0 {
		t.Log("no outputs reported (headless compositor)")
	}
}
