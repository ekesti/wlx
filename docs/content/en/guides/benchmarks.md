+++
title = "Benchmarks"
description = "Measured marshal, event dispatch, live region, and DRM syncobj timings for wlx wire and sys on Linux amd64."
+++

# Benchmarks

Hot-path marshaling, event dispatch, and DRM syncobj ioctls run with zero heap allocations on `wire`.

Measured on Linux `amd64` (Ryzen 7 PRO 8840HS, Go 1.27.3 `CGO_ENABLED=0`), reproducible via:

```sh
go test -bench=. -benchmem . ./dmabuf
```

| Benchmark | `wire` | `sys` | Allocations (`wire` / `sys`) |
| --- | ---: | ---: | --- |
| Scalar request marshal + flush (`BenchmarkMarshalFlushScalar`) | ~`123 ns/op` | ~`344 ns/op` | `0 B/op`, `0 allocs` / `0 B/op`, `0 allocs` |
| String request marshal + flush (`BenchmarkMarshalFlushString`) | ~`112 ns/op` | ~`313 ns/op` | `0 B/op`, `0 allocs` / `0 B/op`, `0 allocs` |
| Scalar event dispatch (`BenchmarkDispatchScalarEvent`) | ~`95 ns/op` | ~`226 ns/op` | `0 B/op`, `0 allocs` / `0 B/op`, `0 allocs` |
| String event dispatch (`BenchmarkDispatchStringEvent`) | ~`107 ns/op` | ~`266 ns/op` | `24 B/op`, `1 alloc` / `24 B/op`, `1 alloc` |
| Live `wl_region` create + destroy (`BenchmarkLiveCreateDestroyRegion`) | ~`2.14 µs/op` | ~`3.06 µs/op` | `0 B/op`, `0 allocs` / `48 B/op`, `1 alloc` |
| DRM syncobj timeline signal + wait (`BenchmarkDRMSyncobjSignalWait`) | ~`3.03 µs/op` | - | `0 B/op`, `0 allocs` |
| DRM syncobj transfer + sync_file export (`BenchmarkDRMSyncobjTransferExport`) | ~`3.17 µs/op` | - | `0 B/op`, `0 allocs` |
