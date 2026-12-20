+++
title = "Backends"
description = "Switch between pure-Go wire and c0/purego sys, inspect NativeHandles for Vulkan/EGL WSI, and clamp versions safely."
+++

# Backends (`wire` and `sys`)

`wlx` separates **how Wayland messages cross the socket** from **how pixels reach a `wl_surface`**:

| Transport backend | DMA-BUF direct (`zwp_linux_dmabuf_v1` + `wp_linux_drm_syncobj_v1`) | Vulkan / EGL WSI (`VK_KHR_wayland_surface`) | CPU SHM (`wl_shm`) |
| --- | --- | --- | --- |
| **`wire`** (pure-Go Unix socket, zero `.so`) | Primary pure-Go GPU path | Not supported (drivers require C pointers) | Supported |
| **`sys`** (`purego` + `c0` over `libwayland-client.so`) | Supported (useful for A/B benchmarks) | Full WSI support (`RawDisplay`/`RawSurface`) | Supported |

## Choosing or overriding a backend

Blank-import the backends you want to ship and select at startup via `wlx.Options` or `WLX_BACKEND=wire|sys`:

```go
import (
	"ekesti.dev/wlx"
	"ekesti.dev/wlx/sys"
	"ekesti.dev/wlx/wire"
)

// Option 1: let wlx.Connect pick (defaults to wire, respects WLX_BACKEND=wire|sys):
conn, err := wlx.Connect(wlx.Options{Backend: wlx.BackendAuto})

// Option 2: force a specific backend directly without importing the other:
wireConn, err := wire.Connect(wlx.Options{})
sysConn, err := sys.Connect(wlx.Options{})
```

To omit `sys` (and its `purego`/`c0` code) from your binary completely, import only `ekesti.dev/wlx/wire`.

## Extracting `wl_display*` and `wl_surface*` for Vulkan / EGL WSI

`sys` implements the optional `wlx.NativeHandles` interface so you can hand real `libwayland-client` pointers straight to `vkCreateWaylandSurfaceKHR` or `eglGetPlatformDisplay`:

```go
if nh, ok := conn.(wlx.NativeHandles); ok {
	wlDisplayPtr := nh.RawDisplay()
	wlSurfacePtr := nh.RawSurface(surf.Object())
	// Pass wlDisplayPtr / wlSurfacePtr to VK_KHR_wayland_surface or EGL WSI.
	_, _ = wlDisplayPtr, wlSurfacePtr
}
```

## Clamping global versions safely (`conn.MaxVersion`)

When running on `sys` against an older system `libwayland-client.so`, a compositor may advertise a newer core interface version than the host `.so` knows about. Always clamp with `conn.MaxVersion` or `wlx.ClampVersion`:

```go
bindVer := wlx.ClampVersion(conn, &core.CompositorInterface, advertisedVer, core.CompositorInterface.Version)
compObj, err := reg.Bind(name, &core.CompositorInterface, bindVer)
```

## How the two transports work under the hood

- **Pure-Go `wire`**: talks directly to `$WAYLAND_SOCKET` (via `wlx.TakeWaylandSocket`) or `$XDG_RUNTIME_DIR/$WAYLAND_DISPLAY` using `recvmsg`/`sendmsg` with `MSG_CMSG_CLOEXEC` and `MSG_CTRUNC` checks. Destroyed objects stay in a `zombie` state retaining their `*InterfaceDesc` until `wl_display.delete_id` arrives, popping and closing any in-flight `h` (FD) arguments so subsequent FDs never desync.
- **`sys` (`purego` + `c0`)**: loads `libwayland-client.so.0` under `CGO_ENABLED=0`, marshals requests via non-variadic `wl_proxy_marshal_array_flags`, routes all events through one `c0` `wl_dispatcher_func_t` callback, `dlsym`s core `wl_*_interface` symbols directly, and materializes extension interfaces in an `mmap`-backed `cArena` invisible to Go's GC.
