### wlx

[![Docs](https://img.shields.io/badge/docs-wlx.ekesti.dev-4ecdc4)](https://wlx.ekesti.dev)
[![CI](https://github.com/ekesti/wlx/actions/workflows/ci.yml/badge.svg)](https://github.com/ekesti/wlx/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/ekesti.dev/wlx.svg)](https://pkg.go.dev/ekesti.dev/wlx)

Dual-backend Wayland client protocol library and DMA-BUF presentation toolkit for Go (`CGO_ENABLED=0` on Linux `amd64` and `arm64`). Read the full documentation at [wlx.ekesti.dev](https://wlx.ekesti.dev).

`wlx` speaks the Wayland protocol over two interchangeable backends behind one `wlx.Transport` interface: a pure-Go Unix socket wire backend (`wire`) with zero `libwayland-client.so` runtime dependency, and a no-`cgo` `libwayland-client.so` backend (`sys`) built on [`purego`](https://github.com/ebitengine/purego) and [`c0`](https://c0.ekesti.dev) that exposes raw `wl_display*` and `wl_surface*` pointers for `VK_KHR_wayland_surface` and EGL WSI.

#### Why wlx?

Go Wayland clients typically hit a trade-off between two approaches:

- **`cgo` + `libwayland-client` bindings** expose real `wl_display*` / `wl_surface*` pointers for Vulkan/EGL WSI, but require a C toolchain, break `CGO_ENABLED=0` cross-compilation, and pay `cgo` call overhead on every request and event.
- **Pure-Go wire libraries** build with `CGO_ENABLED=0`, but cannot hand a `wl_display*` or `wl_surface*` to drivers when traditional WSI is needed, and often omit modern presentation plumbing (`zwp_linux_dmabuf_v1` v4 feedback tranches, DRM syncobj explicit sync, zombie FD draining).

`wlx` combines both under one generated Go API:

- Use **`wire`** for pure-Go Wayland clients, `wl_shm` software buffers, and headless Vulkan DMA-BUF presentation (`zwp_linux_dmabuf_v1` + `wp_linux_drm_syncobj_v1`) with zero `libwayland-client.so` dependency.
- Use **`sys`** (still `CGO_ENABLED=0`) whenever you need `RawDisplay()` / `RawSurface()` for `VK_KHR_wayland_surface` or EGL WSI, with automatic version clamping against the host `libwayland-client.so` via `conn.MaxVersion(...)`.
- Switch backends at startup via `wlx.Options{Backend: ...}` or `WLX_BACKEND=wire|sys` without changing protocol or event-loop code.

#### Quick Start

```sh
go get ekesti.dev/wlx
```

Import one or both transport backends (or call `wire.Connect` / `sys.Connect` directly):

```go
package main

import (
	"fmt"
	"log"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	_ "ekesti.dev/wlx/sys"
	_ "ekesti.dev/wlx/wire"
)

func main() {
	// Uses wire by default (or WLX_BACKEND=wire|sys).
	conn, err := wlx.Connect(wlx.Options{Backend: wlx.BackendAuto})
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()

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

	// Clamp to the version supported by both the compositor and active backend.
	bindVer := min(compVer, conn.MaxVersion(&core.CompositorInterface))
	compObj, err := reg.Bind(compName, &core.CompositorInterface, bindVer)
	if err != nil {
		log.Fatal(err)
	}

	comp := core.CompositorFromObject(compObj)
	fmt.Printf("connected via %s (wl_compositor v%d, id=%d)\n", conn.BackendName(), bindVer, comp.ID())
}
```

For `epoll`-based event loops, both `wire` and `sys` support the standard Wayland `PrepareRead` -> `Flush` (returning `unix.EAGAIN` on socket backpressure while a read is prepared so callers can register `EPOLLOUT`) -> `ReadEvents` / `CancelRead` -> `DispatchPending` lifecycle.

For a complete zero-`libwayland` GPU rendering and explicit-sync presentation loop, see [`examples/vulkan-dmabuf`](examples/vulkan-dmabuf/main.go).

#### Documentation

Full guides and package reference live at [wlx.ekesti.dev](https://wlx.ekesti.dev):

- [Getting Started](https://wlx.ekesti.dev/guides/getting-started): `globals.Bind`, `shm.NewRing`, and `loop.New` epoll loops
- [Backends](https://wlx.ekesti.dev/guides/backends): pure-Go `wire` vs `c0`/`purego` `sys`, `NativeHandles`, and `ClampVersion`
- [DMA-BUF and Sync](https://wlx.ekesti.dev/guides/dmabuf-and-sync): feedback tranches, DRM render nodes, and `dmabuf.Surface` explicit sync
- [Code Generation](https://wlx.ekesti.dev/guides/codegen): generating custom Wayland XML bindings with `cmd/wlx-gen`
- [Benchmarks](https://wlx.ekesti.dev/guides/benchmarks) and [Packages](https://wlx.ekesti.dev/reference/packages)

#### Packages

| Package | Description |
| --- | --- |
| `wlx` | `Transport`, `Object`, `InterfaceDesc`, `Fixed`, `ProtocolError`, and backend registration (`Connect`, `TakeWaylandSocket`) |
| `wire` | Pure-Go Unix socket Wayland wire transport (`SCM_RIGHTS`, zombie FD draining, ID recycling, non-blocking `Flush` under `PrepareRead`) |
| `sys` | `CGO_ENABLED=0` `libwayland-client.so` transport via `purego` + `c0` with `RawDisplay()` / `RawSurface()` WSI pointers |
| `proto/core` | Core `wayland.xml` bindings (`wl_display`, `wl_registry`, `wl_compositor`, `wl_surface`, `wl_seat`, `wl_shm`, `wl_output`, etc.) |
| `proto/xdg` | `xdg-shell`, `xdg-activation-v1`, `xdg-decoration-unstable-v1`, `xdg-foreign-unstable-v2`, `xdg-output-unstable-v1` |
| `proto/wp` | `linux-dmabuf-v1`, `linux-drm-syncobj-v1`, `presentation-time`, `ext-data-control-v1`, `viewporter`, `fractional-scale-v1`, `cursor-shape-v1` |
| `proto/zwp` | `text-input-unstable-v3` |
| `proto/wlr` | `wlr-layer-shell-unstable-v1`, `wlr-data-control-unstable-v1` |
| `dmabuf` | `zwp_linux_dmabuf_v1` v4 feedback/tranche watcher, DRM render-node lookup, pure-Go `DRM_IOCTL_SYNCOBJ_*` timeline sync, `SYNC_IOC_MERGE`, and swapchain helpers |
| `shm` | `memfd_create`-backed `wl_shm_pool`, double/triple-buffered `Ring`, and `Ring.Present` / `PresentOffset` surface commit helpers |
| `globals` | Standard desktop Wayland global binder with automatic `MaxVersion` clamping, `xdg_wm_base` ping/pong replies, and pluggable manager delegation |
| `loop` | Linux `epoll` + `eventfd` + `timerfd` event loop driving `PrepareRead`/`Flush`/`ReadEvents`/`DispatchPending`, cross-thread `Post`/`Signal`/`Wake`/`Quit`, and monotonic `Timer`s |
| `output` | `wl_output` + `zxdg_output_v1` monitor state manager with deterministic sorting, logical bounds, rotation, scale, and refresh-rate queries |
| `seat` | `wl_seat` capability hotplug (`wl_pointer`, `wl_keyboard`, `wl_touch`), `wp_cursor_shape_v1` cursor updates, `wl_pointer` scroll-frame aggregation (`AxisFrame`), and XKB keymap mmap |
| `xkb` | `CGO_ENABLED=0` `libxkbcommon.so.0` wrapper via `purego` for Wayland keymap compilation, modifier state, key repeat, keysyms, and UTF-8 text |
| `ime` | Double-buffered `zwp_text_input_v3` client with UTF-8-safe 4000-byte surrounding-text clamping, enable/disable tracking, and reentrant commit deferral |
| `data` | Unified clipboard and drag-and-drop across `ext_data_control_v1`, `zwlr_data_control_v1`, and `wl_data_device`, including pipe transfer and source cancellation |
| `surface` | Helpers for `wl_surface` opaque/input regions, `wp_viewport`/buffer-scale sizing, unmapping, `xdg_toplevel` state decoding, and `zxdg_exporter_v2` foreign handles |
| `cmd/wlx-gen` | XML protocol binding generator targeting both `wire` and `sys` |

#### Code Generation

`cmd/wlx-gen` generates typed Go protocol wrappers and shared `wlx.InterfaceDesc` tables from standard Wayland XML files (verified against upstream `wayland-scanner` signatures in [`proto/scanner_oracle_test.go`](proto/scanner_oracle_test.go)):

```sh
go install ekesti.dev/wlx/cmd/wlx-gen@latest

wlx-gen \
  -xml path/to/my-protocol.xml \
  -pkg myproto \
  -out myproto_gen.go \
  -strip zmy_,my_ \
  -dep ekesti.dev/wlx/proto/core:wl_:/usr/share/wayland/wayland.xml
```

#### Performance

Hot-path marshaling, event dispatch, and DRM syncobj ioctls run with zero heap allocations on `wire`.

Measured on Linux `amd64` (Ryzen 7 PRO 8840HS, Go 1.27.3 `CGO_ENABLED=0`, reproducible via `go test -bench=. -benchmem . ./dmabuf`):

| Benchmark | `wire` | `sys` | Allocations (`wire` / `sys`) |
| --- | ---: | ---: | --- |
| Scalar request marshal + flush (`BenchmarkMarshalFlushScalar`) | ~`123 ns/op` | ~`344 ns/op` | `0 B/op`, `0 allocs` / `0 B/op`, `0 allocs` |
| String request marshal + flush (`BenchmarkMarshalFlushString`) | ~`112 ns/op` | ~`313 ns/op` | `0 B/op`, `0 allocs` / `0 B/op`, `0 allocs` |
| Scalar event dispatch (`BenchmarkDispatchScalarEvent`) | ~`95 ns/op` | ~`226 ns/op` | `0 B/op`, `0 allocs` / `0 B/op`, `0 allocs` |
| String event dispatch (`BenchmarkDispatchStringEvent`) | ~`107 ns/op` | ~`266 ns/op` | `24 B/op`, `1 alloc` / `24 B/op`, `1 alloc` |
| Live `wl_region` create + destroy (`BenchmarkLiveCreateDestroyRegion`) | ~`2.14 µs/op` | ~`3.06 µs/op` | `0 B/op`, `0 allocs` / `48 B/op`, `1 alloc` |
| DRM syncobj timeline signal + wait (`BenchmarkDRMSyncobjSignalWait`) | ~`3.03 µs/op` | - | `0 B/op`, `0 allocs` |
| DRM syncobj transfer + sync_file export (`BenchmarkDRMSyncobjTransferExport`) | ~`3.17 µs/op` | - | `0 B/op`, `0 allocs` |

### License

[MIT](LICENSE). Made by [Ray](https://github.com/so1ve) & [Ekesti Labs](https://github.com/ekesti) with ♥️
