//go:build linux && (amd64 || arm64)

package wlx_test

import (
	"encoding/binary"
	"os"
	"testing"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/xdg"
	"github.com/ekesti/wlx/sys"
	"github.com/ekesti/wlx/wire"
	"golang.org/x/sys/unix"
)

type benchBackend struct {
	name    string
	backend wlx.Backend
	fromFD  func(int) (wlx.Transport, error)
}

var benchBackends = []benchBackend{
	{
		name:    "wire",
		backend: wlx.BackendWire,
		fromFD: func(fd int) (wlx.Transport, error) {
			return wire.ConnectFD(fd)
		},
	},
	{
		name:    "sys",
		backend: wlx.BackendSys,
		fromFD: func(fd int) (wlx.Transport, error) {
			return sys.ConnectFD(fd)
		},
	},
}

func makeSocketPairConn(b *testing.B, bb benchBackend) (wlx.Transport, int, func()) {
	b.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		b.Fatalf("Socketpair: %v", err)
	}
	conn, err := bb.fromFD(fds[0])
	if err != nil {
		_ = unix.Close(fds[0])
		_ = unix.Close(fds[1])
		b.Fatalf("ConnectFD(%s): %v", bb.name, err)
	}
	return conn, fds[1], func() {
		_ = conn.Close()
		_ = unix.Close(fds[1])
	}
}

func startDrain(fd int) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 32*1024)
		for {
			n, err := unix.Read(fd, buf)
			if n <= 0 || err != nil {
				return
			}
		}
	}()
	return done
}

func appendBenchWireMsg(dst []byte, objID uint32, opcode uint16, payload []byte) []byte {
	size := uint32(8 + len(payload))
	dst = binary.LittleEndian.AppendUint32(dst, objID)
	dst = binary.LittleEndian.AppendUint32(dst, (size<<16)|uint32(opcode))
	return append(dst, payload...)
}

func writeAllFD(b *testing.B, fd int, data []byte) {
	b.Helper()
	for len(data) > 0 {
		n, err := unix.Write(fd, data)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			b.Fatalf("write socketpair: %v", err)
		}
		data = data[n:]
	}
}

// BenchmarkMarshalFlushScalar compares wire vs sys request marshaling + periodic
// flush for a 4-int scalar request (wl_surface.damage_buffer) over a socketpair.
func BenchmarkMarshalFlushScalar(b *testing.B) {
	for _, bb := range benchBackends {
		b.Run(bb.name, func(b *testing.B) {
			conn, srvFD, cleanup := makeSocketPairConn(b, bb)
			drained := startDrain(srvFD)
			defer func() {
				cleanup()
				<-drained
			}()

			disp := core.DisplayFromObject(conn.Display())
			reg, err := disp.GetRegistry()
			if err != nil {
				b.Fatalf("GetRegistry: %v", err)
			}
			compObj, err := reg.Bind(1, &core.CompositorInterface, 4)
			if err != nil {
				b.Fatalf("Bind compositor: %v", err)
			}
			surf, err := core.CompositorFromObject(compObj).CreateSurface()
			if err != nil {
				b.Fatalf("CreateSurface: %v", err)
			}
			if err := conn.Flush(); err != nil {
				b.Fatalf("initial Flush: %v", err)
			}

			b.SetBytes(24) // 8B header + 4*4B args
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := surf.DamageBuffer(0, 0, 1920, 1080); err != nil {
					b.Fatalf("DamageBuffer: %v", err)
				}
				if i&63 == 63 {
					if err := conn.Flush(); err != nil {
						b.Fatalf("Flush: %v", err)
					}
				}
			}
			if err := conn.Flush(); err != nil {
				b.Fatalf("final Flush: %v", err)
			}
			b.StopTimer()
		})
	}
}

// BenchmarkMarshalFlushString compares wire vs sys request marshaling for a
// string-bearing request (xdg_toplevel.set_title) over a socketpair.
func BenchmarkMarshalFlushString(b *testing.B) {
	const title = "wlx benchmark window title"
	for _, bb := range benchBackends {
		b.Run(bb.name, func(b *testing.B) {
			conn, srvFD, cleanup := makeSocketPairConn(b, bb)
			drained := startDrain(srvFD)
			defer func() {
				cleanup()
				<-drained
			}()

			disp := core.DisplayFromObject(conn.Display())
			reg, err := disp.GetRegistry()
			if err != nil {
				b.Fatalf("GetRegistry: %v", err)
			}
			compObj, _ := reg.Bind(1, &core.CompositorInterface, 4)
			wmObj, _ := reg.Bind(2, &xdg.WmBaseInterface, 1)
			surf, _ := core.CompositorFromObject(compObj).CreateSurface()
			xdgSurf, _ := xdg.WmBaseFromObject(wmObj).GetXdgSurface(surf)
			top, err := xdgSurf.GetToplevel()
			if err != nil {
				b.Fatalf("GetToplevel: %v", err)
			}
			if err := conn.Flush(); err != nil {
				b.Fatalf("initial Flush: %v", err)
			}

			b.SetBytes(int64(8 + 4 + ((len(title) + 1 + 3) &^ 3)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := top.SetTitle(title); err != nil {
					b.Fatalf("SetTitle: %v", err)
				}
				if i&63 == 63 {
					if err := conn.Flush(); err != nil {
						b.Fatalf("Flush: %v", err)
					}
				}
			}
			if err := conn.Flush(); err != nil {
				b.Fatalf("final Flush: %v", err)
			}
			b.StopTimer()
		})
	}
}

// BenchmarkDispatchScalarEvent compares wire vs sys event ingestion and callback
// dispatch for wl_pointer.motion(time, surface_x, surface_y) batches.
func BenchmarkDispatchScalarEvent(b *testing.B) {
	const batch = 64
	for _, bb := range benchBackends {
		b.Run(bb.name, func(b *testing.B) {
			conn, srvFD, cleanup := makeSocketPairConn(b, bb)
			defer cleanup()

			disp := core.DisplayFromObject(conn.Display())
			reg, err := disp.GetRegistry()
			if err != nil {
				b.Fatalf("GetRegistry: %v", err)
			}
			ptrObj, err := reg.Bind(1, &core.PointerInterface, 1)
			if err != nil {
				b.Fatalf("Bind pointer: %v", err)
			}
			if err := conn.Flush(); err != nil {
				b.Fatalf("Flush: %v", err)
			}
			// Drain client registration bytes on server side.
			tmp := make([]byte, 4096)
			_, _ = unix.Read(srvFD, tmp)

			var count int
			var sink wlx.Fixed
			ptr := core.PointerFromObject(ptrObj)
			ptr.SetListener(core.PointerListener{
				Motion: func(_ uint32, x, y wlx.Fixed) {
					count++
					sink += x + y
				},
			})

			// Pre-build a 64-event batch of wl_pointer.motion (opcode 2, args: uff).
			var payload [12]byte
			binary.LittleEndian.PutUint32(payload[0:4], 12345)
			binary.LittleEndian.PutUint32(payload[4:8], uint32(wlx.FixedFromInt(640)))
			binary.LittleEndian.PutUint32(payload[8:12], uint32(wlx.FixedFromInt(360)))
			var single []byte
			single = appendBenchWireMsg(single, ptr.ID(), 2, payload[:])
			batchBytes := make([]byte, 0, len(single)*batch)
			for i := 0; i < batch; i++ {
				batchBytes = append(batchBytes, single...)
			}

			b.SetBytes(int64(len(single)))
			b.ReportAllocs()
			b.ResetTimer()

			remaining := b.N
			for remaining > 0 {
				n := min(remaining, batch)
				writeAllFD(b, srvFD, batchBytes[:n*len(single)])
				target := count + n
				for count < target {
					ready, err := conn.PrepareRead()
					if err != nil {
						b.Fatalf("PrepareRead: %v", err)
					}
					if ready {
						if err := conn.ReadEvents(); err != nil {
							b.Fatalf("ReadEvents: %v", err)
						}
					}
					if err := conn.DispatchPending(); err != nil {
						b.Fatalf("DispatchPending: %v", err)
					}
				}
				remaining -= n
			}
			b.StopTimer()
			_ = sink
		})
	}
}

// BenchmarkDispatchStringEvent compares wire vs sys event dispatch for
// wl_registry.global(name, interface, version) string events.
func BenchmarkDispatchStringEvent(b *testing.B) {
	const batch = 64
	const ifaceStr = "zwp_linux_dmabuf_v1"
	for _, bb := range benchBackends {
		b.Run(bb.name, func(b *testing.B) {
			conn, srvFD, cleanup := makeSocketPairConn(b, bb)
			defer cleanup()

			disp := core.DisplayFromObject(conn.Display())
			reg, err := disp.GetRegistry()
			if err != nil {
				b.Fatalf("GetRegistry: %v", err)
			}
			if err := conn.Flush(); err != nil {
				b.Fatalf("Flush: %v", err)
			}
			tmp := make([]byte, 4096)
			_, _ = unix.Read(srvFD, tmp)

			var count int
			var sink int
			reg.SetListener(core.RegistryListener{
				Global: func(_ uint32, iface string, _ uint32) {
					count++
					sink += len(iface)
				},
			})

			var payload []byte
			payload = binary.LittleEndian.AppendUint32(payload, 7)
			strLen := len(ifaceStr) + 1
			payload = binary.LittleEndian.AppendUint32(payload, uint32(strLen))
			payload = append(payload, ifaceStr...)
			payload = append(payload, 0)
			for len(payload)%4 != 0 {
				payload = append(payload, 0)
			}
			payload = binary.LittleEndian.AppendUint32(payload, 6)

			var single []byte
			single = appendBenchWireMsg(single, reg.ID(), 0, payload)
			batchBytes := make([]byte, 0, len(single)*batch)
			for i := 0; i < batch; i++ {
				batchBytes = append(batchBytes, single...)
			}

			b.SetBytes(int64(len(single)))
			b.ReportAllocs()
			b.ResetTimer()

			remaining := b.N
			for remaining > 0 {
				n := min(remaining, batch)
				writeAllFD(b, srvFD, batchBytes[:n*len(single)])
				target := count + n
				for count < target {
					ready, err := conn.PrepareRead()
					if err != nil {
						b.Fatalf("PrepareRead: %v", err)
					}
					if ready {
						if err := conn.ReadEvents(); err != nil {
							b.Fatalf("ReadEvents: %v", err)
						}
					}
					if err := conn.DispatchPending(); err != nil {
						b.Fatalf("DispatchPending: %v", err)
					}
				}
				remaining -= n
			}
			b.StopTimer()
			_ = sink
		})
	}
}

func connectLiveBench(b *testing.B, bb benchBackend) (wlx.Transport, core.Compositor) {
	b.Helper()
	if os.Getenv("WAYLAND_DISPLAY") == "" {
		b.Skip("WAYLAND_DISPLAY not set")
	}
	conn, err := wlx.Connect(wlx.Options{Backend: bb.backend})
	if err != nil {
		b.Fatalf("Connect(%s): %v", bb.name, err)
	}
	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		_ = conn.Close()
		b.Fatalf("GetRegistry: %v", err)
	}
	var compName, compVer uint32
	reg.SetListener(core.RegistryListener{
		Global: func(name uint32, iface string, version uint32) {
			if iface == core.CompositorInterface.Name {
				compName = name
				compVer = min(version, core.CompositorInterface.Version)
			}
		},
	})
	if err := conn.Roundtrip(); err != nil {
		_ = conn.Close()
		b.Fatalf("Roundtrip: %v", err)
	}
	if compName == 0 {
		_ = conn.Close()
		b.Skip("compositor does not advertise wl_compositor")
	}
	compObj, err := reg.Bind(compName, &core.CompositorInterface, compVer)
	if err != nil {
		_ = conn.Close()
		b.Fatalf("Bind wl_compositor: %v", err)
	}
	return conn, core.CompositorFromObject(compObj)
}

// BenchmarkLiveRoundtrip measures end-to-end wl_display.sync roundtrip latency
// against the live Wayland compositor for wire vs sys.
func BenchmarkLiveRoundtrip(b *testing.B) {
	for _, bb := range benchBackends {
		b.Run(bb.name, func(b *testing.B) {
			conn, _ := connectLiveBench(b, bb)
			defer conn.Close()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := conn.Roundtrip(); err != nil {
					b.Fatalf("Roundtrip: %v", err)
				}
			}
			b.StopTimer()
		})
	}
}

// BenchmarkLiveCreateDestroyRegion measures object creation + scalar request +
// destruction + ID recycling against the live Wayland compositor for wire vs sys.
func BenchmarkLiveCreateDestroyRegion(b *testing.B) {
	for _, bb := range benchBackends {
		b.Run(bb.name, func(b *testing.B) {
			conn, comp := connectLiveBench(b, bb)
			defer conn.Close()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				reg, err := comp.CreateRegion()
				if err != nil {
					b.Fatalf("CreateRegion: %v", err)
				}
				if err := reg.Add(0, 0, 1920, 1080); err != nil {
					b.Fatalf("Region.Add: %v", err)
				}
				if err := reg.Destroy(); err != nil {
					b.Fatalf("Region.Destroy: %v", err)
				}
				if i&63 == 63 {
					if err := conn.Roundtrip(); err != nil {
						b.Fatalf("Roundtrip: %v", err)
					}
				}
			}
			if err := conn.Roundtrip(); err != nil {
				b.Fatalf("final Roundtrip: %v", err)
			}
			b.StopTimer()
		})
	}
}
