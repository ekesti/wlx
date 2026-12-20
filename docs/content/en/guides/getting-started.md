+++
title = "Getting Started"
description = "Connect to Wayland, bind globals, draw via wl_shm, and run a race-free epoll event loop with wlx/loop."
+++

# Getting Started

```sh
go get ekesti.dev/wlx
```

## 1. Connect and bind globals

You can bind globals directly via `core.Registry` or let `ekesti.dev/wlx/globals` bind all standard desktop globals (with automatic `MaxVersion` clamping and `xdg_wm_base.ping`/`pong` replies):

::code-group

```go [Using wlx/globals (recommended)]
package main

import (
	"fmt"
	"log"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/globals"
	_ "ekesti.dev/wlx/sys"
	_ "ekesti.dev/wlx/wire"
)

func main() {
	conn, err := wlx.Connect(wlx.Options{Backend: wlx.BackendAuto})
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()

	// Pass optional managers (output.Manager, seat.Manager, data.Device, ime.Client)
	// as extra handlers to globals.Bind.
	g, err := globals.Bind(conn)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("backend=%s compositor=%d shm=%d xdg=%d\n",
		conn.BackendName(), g.Compositor.ID(), g.Shm.ID(), g.XdgWmBase.ID())
}
```

```go [Manual wl_registry.Bind]
disp := core.DisplayFromObject(conn.Display())
reg, err := disp.GetRegistry()
if err != nil {
	log.Fatal(err)
}

var compName, compVer uint32
reg.SetListener(core.RegistryListener{
	Global: func(name uint32, iface string, version uint32) {
		if iface == core.CompositorInterface.Name {
			compName, compVer = name, version
		}
	},
})
if err := conn.Roundtrip(); err != nil {
	log.Fatal(err)
}

bindVer := wlx.ClampVersion(conn, &core.CompositorInterface, compVer, core.CompositorInterface.Version)
compObj, err := reg.Bind(compName, &core.CompositorInterface, bindVer)
if err != nil {
	log.Fatal(err)
}
comp := core.CompositorFromObject(compObj)
```

::

## 2. Software presentation with `wlx/shm`

`shm.NewRing` manages a multi-buffered `memfd_create` pool and handles `wl_buffer.release` recycling automatically:

```go
ring := shm.NewRing(g.Shm, 2) // double-buffered
defer ring.Close()

// Fill a 400x300 ARGB8888 buffer (little-endian B, G, R, A):
const w, h = 400, 300
pixels := make([]byte, w*h*4)
for i := 0; i < len(pixels); i += 4 {
	pixels[i+0] = 0xc4 // B
	pixels[i+1] = 0xcd // G
	pixels[i+2] = 0x4e // R
	pixels[i+3] = 0xff // A
}

// Attaches the next free buffer, damages the surface, and commits:
if err := ring.Present(surf, pixels, w*4, w, h, true, nil); err != nil {
	log.Printf("present: %v", err)
}
```

## 3. Drive events, timers, and cross-thread wakeups with `wlx/loop`

`loop.New` wraps the exact Wayland `PrepareRead` -> `Flush` (`EAGAIN` -> `EPOLLOUT`) -> `epoll_wait` -> `ReadEvents`/`CancelRead` -> `DispatchPending` sequence alongside `eventfd` wakeups and `timerfd` timers:

```go
runtime.LockOSThread()
defer runtime.UnlockOSThread()

evLoop, err := loop.New(conn, func() {
	// Coalesced callback fired on the main loop thread whenever evLoop.Signal() is called.
	redraw()
})
if err != nil {
	log.Fatal(err)
}
defer evLoop.Close()

// Monotonic repeating timer on the loop thread:
tick, err := evLoop.AddTimer(func() {
	stepAnimation()
})
if err != nil {
	log.Fatal(err)
}
tick.Arm(16*time.Millisecond, 16*time.Millisecond)

// From any worker goroutine, post closures or wake the loop safely:
go func() {
	time.Sleep(time.Second)
	evLoop.Post(func() {
		_ = top.SetTitle("Updated from goroutine")
	})
	evLoop.Signal()
}()

if err := evLoop.Run(); err != nil {
	log.Fatal(err)
}
```

For headless GPU rendering over pure-Go `wire`, see [DMA-BUF and Sync](/guides/dmabuf-and-sync) or [`examples/vulkan-dmabuf`](https://github.com/ekesti/wlx/blob/main/examples/vulkan-dmabuf/main.go).
