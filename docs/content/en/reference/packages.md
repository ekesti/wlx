+++
title = "Packages"
description = "All 19 packages in ekesti.dev/wlx across transports, generated protocols, DMA-BUF/SHM presentation, input, and event loops."
+++

# Packages (`ekesti.dev/wlx`)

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
