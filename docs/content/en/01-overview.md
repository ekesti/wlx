+++
title = "wlx Overview"
nav_title = "Overview"
description = "Dual-backend Wayland client protocol library and DMA-BUF presentation toolkit for CGO_ENABLED=0 Go."
+++

# wlx Overview

`wlx` (`ekesti.dev/wlx`) is a dual-backend Wayland client protocol library and DMA-BUF presentation toolkit for pure Go :badge[CGO_ENABLED=0]{variant="accent"} :badge[Linux amd64 / arm64]{variant="info"} :badge[wire + sys]{variant="success"}.

One generated Go API runs over two interchangeable `wlx.Transport` backends:

- **`wire`**: pure-Go Unix domain socket transport with zero `libwayland-client.so` dependency, `SCM_RIGHTS` FD passing, zombie FD draining, and zero-alloc marshaling.
- **`sys`**: `CGO_ENABLED=0` `libwayland-client.so` transport via [`purego`](https://github.com/ebitengine/purego) + [`c0`](https://c0.ekesti.dev) exposing `RawDisplay()` and `RawSurface()` for `VK_KHR_wayland_surface` and EGL WSI.

## 30-second window with `globals`, `shm`, and `loop`

::code-group

```go [main.go]
package main

import (
	"log"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/globals"
	"ekesti.dev/wlx/loop"
	"ekesti.dev/wlx/proto/xdg"
	"ekesti.dev/wlx/shm"
	_ "ekesti.dev/wlx/sys"
	_ "ekesti.dev/wlx/wire"
)

func main() {
	conn, err := wlx.Connect(wlx.Options{Backend: wlx.BackendAuto})
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()

	// Binds wl_compositor, wl_shm, xdg_wm_base (+ automatic ping/pong), etc.
	g, err := globals.Bind(conn)
	if err != nil {
		log.Fatal(err)
	}

	surf, _ := g.Compositor.CreateSurface()
	xdgSurf, _ := g.XdgWmBase.GetXdgSurface(surf)
	top, _ := xdgSurf.GetToplevel()
	_ = top.SetTitle("Hello wlx")

	ring := shm.NewRing(g.Shm, 2)
	defer ring.Close()

	evLoop, err := loop.New(conn, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer evLoop.Close()

	xdgSurf.SetListener(xdg.SurfaceListener{
		Configure: func(serial uint32) {
			_ = xdgSurf.AckConfigure(serial)
			pixels := make([]byte, 320*200*4) // ARGB8888
			_ = ring.Present(surf, pixels, 320*4, 320, 200, true, nil)
		},
	})
	top.SetListener(xdg.ToplevelListener{
		Close: func() { evLoop.Quit() },
	})

	_ = surf.Commit()
	log.Fatal(evLoop.Run())
}
```

```sh [run]
go get ekesti.dev/wlx

# Run with pure-Go wire (default, zero libwayland-client.so):
CGO_ENABLED=0 go run .

# Switch to libwayland-client backend without changing code:
WLX_BACKEND=sys CGO_ENABLED=0 go run .
```

::

## Guides and Reference

:::cards{cols=2}
::card{title="Getting Started" href="/guides/getting-started" badge="Start" description="Connect, bind globals with globals.Bind or manually, present SHM buffers, and drive wlx/loop."}
::
::card{title="Backends" href="/guides/backends" badge="Transport" description="Switch wire vs sys, extract RawDisplay/RawSurface for WSI, and clamp protocol versions."}
::
::card{title="DMA-BUF and Sync" href="/guides/dmabuf-and-sync" badge="GPU" description="Complete Go code for FeedbackWatcher, DRM render nodes, dmabuf.Surface, and syncobj timelines."}
::
::card{title="XML Code Generation" href="/guides/codegen" badge="Tooling" description="Turn a Wayland XML protocol into typed Go wrappers and listeners with cmd/wlx-gen."}
::
::card{title="Benchmarks" href="/guides/benchmarks" badge="Perf" description="Measured wire vs sys marshaling, event dispatch, and DRM syncobj timings on Linux amd64."}
::
::card{title="Packages Reference" href="/reference/packages" badge="19 Packages" description="Full directory of core, protocol, presentation, input, clipboard, IME, and loop packages."}
::
:::
