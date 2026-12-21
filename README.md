## wlx

[![Docs](https://img.shields.io/badge/docs-wlx.ekesti.dev-4ecdc4)](https://wlx.ekesti.dev)
[![CI](https://github.com/ekesti/wlx/actions/workflows/ci.yml/badge.svg)](https://github.com/ekesti/wlx/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/ekesti.dev/wlx.svg)](https://pkg.go.dev/ekesti.dev/wlx)

Dual-backend Wayland client protocol library and DMA-BUF presentation toolkit for Go (`CGO_ENABLED=0` on Linux `amd64` and `arm64`).

- **Two backends, one API:** pure-Go Unix socket transport (`wire`, zero `libwayland-client.so` dependency, zero-alloc hot paths) and no-`cgo` `libwayland-client.so` transport (`sys` via [`purego`](https://github.com/ebitengine/purego) and [`c0`](https://c0.ekesti.dev)) with `RawDisplay()` / `RawSurface()` for Vulkan and EGL WSI.
- **Complete desktop plumbing:** generated `core`, `xdg`, `wp`, `zwp`, and `wlr` bindings plus `dmabuf` (v4 feedback tranches and pure-Go DRM syncobj explicit sync), `shm`, `globals`, `loop`, `output`, `seat`, `xkb`, `ime`, `data`, `surface`, and `cmd/wlx-gen`.

### Quick Start

```sh
go get ekesti.dev/wlx
```

```go
import (
	"ekesti.dev/wlx"
	"ekesti.dev/wlx/globals"
	_ "ekesti.dev/wlx/sys"
	_ "ekesti.dev/wlx/wire"
)

conn, err := wlx.Connect(wlx.Options{Backend: wlx.BackendAuto}) // wire by default, or WLX_BACKEND=sys
if err != nil {
	log.Fatal(err)
}
defer conn.Close()

g, err := globals.Bind(conn)
if err != nil {
	log.Fatal(err)
}
fmt.Printf("backend=%s compositor=%d\n", conn.BackendName(), g.Compositor.ID())
```

### Links

- [Documentation](https://wlx.ekesti.dev)
- [Benchmarks](https://wlx.ekesti.dev/guides/benchmarks)

### License

Copyright © 2026 [Ray](https://github.com/so1ve) ([Ekesti Labs](https://github.com/ekesti))

`wlx` is licensed under the [MIT License](LICENSE).
