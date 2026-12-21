//go:build linux

package globals_test

import (
	"encoding/binary"
	"io"
	"os"
	"sync/atomic"
	"testing"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/data"
	"ekesti.dev/wlx/globals"
	"ekesti.dev/wlx/output"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wlr"
	"ekesti.dev/wlx/proto/wp"
	"ekesti.dev/wlx/seat"
	"ekesti.dev/wlx/sys"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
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

func appendWlString(dst []byte, s string) []byte {
	n := uint32(len(s) + 1)
	dst = binary.LittleEndian.AppendUint32(dst, n)
	dst = append(dst, s...)
	dst = append(dst, 0)
	for len(dst)%4 != 0 {
		dst = append(dst, 0)
	}
	return dst
}

func appendWlMsg(dst []byte, objID uint32, opcode uint16, payload []byte) []byte {
	size := uint32(8 + len(payload))
	dst = binary.LittleEndian.AppendUint32(dst, objID)
	dst = binary.LittleEndian.AppendUint32(dst, (size<<16)|uint32(opcode))
	return append(dst, payload...)
}

type fakeHyprlandStats struct {
	wlrDevCreated   atomic.Int32
	wlrDevDestroyed atomic.Int32
	extDevCreated   atomic.Int32
}

// startFakeHyprlandServer simulates a compositor advertising wl_seat BEFORE
// zwlr_data_control_manager_v1 BEFORE ext_data_control_manager_v1, emitting
// server-created data_offer(new_id >= 0xff000000) events immediately on every
// get_data_device call (reproducing Hyprland v0.57.2 / incipit#61).
func startFakeHyprlandServer(t *testing.T, serverFD int) (*fakeHyprlandStats, chan struct{}) {
	t.Helper()
	stats := &fakeHyprlandStats{}
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer unix.Close(serverFD)

		var (
			buf          []byte
			tmp          [4096]byte
			regID        uint32
			wlrMgrID     uint32
			extMgrID     uint32
			wlrDevID     uint32
			nextServerID uint32 = 0xff000000
		)

		send := func(b []byte) bool {
			for len(b) > 0 {
				n, err := unix.Write(serverFD, b)
				if err != nil {
					return false
				}
				b = b[n:]
			}
			return true
		}

		emitGlobal := func(out []byte, name uint32, iface string, ver uint32) []byte {
			var p []byte
			p = binary.LittleEndian.AppendUint32(p, name)
			p = appendWlString(p, iface)
			p = binary.LittleEndian.AppendUint32(p, ver)
			return appendWlMsg(out, regID, 0, p) // wl_registry.global
		}

		emitOffer := func(out []byte, devID uint32, selOp uint16, mime string) []byte {
			offerID := nextServerID
			nextServerID++
			var pNew, pMime, pSel []byte
			pNew = binary.LittleEndian.AppendUint32(pNew, offerID)
			out = appendWlMsg(out, devID, 0, pNew) // data_offer(new_id)
			pMime = appendWlString(pMime, mime)
			out = appendWlMsg(out, offerID, 0, pMime) // offer(mime)
			pSel = binary.LittleEndian.AppendUint32(pSel, offerID)
			out = appendWlMsg(out, devID, selOp, pSel) // selection(1) or primary_selection(3)
			return out
		}

		for {
			n, err := unix.Read(serverFD, tmp[:])
			if n <= 0 || err != nil {
				if err == io.EOF || n == 0 {
					return
				}
				return
			}
			buf = append(buf, tmp[:n]...)
			var out []byte
			for len(buf) >= 8 {
				objID := binary.LittleEndian.Uint32(buf[0:4])
				word := binary.LittleEndian.Uint32(buf[4:8])
				opcode := uint16(word & 0xffff)
				size := int(word >> 16)
				if size < 8 || len(buf) < size {
					break
				}
				payload := buf[8:size]
				buf = buf[size:]

				switch {
				case objID == 1 && opcode == 0: // wl_display.sync(cb)
					cbID := binary.LittleEndian.Uint32(payload[0:4])
					var pDone, pDel []byte
					pDone = binary.LittleEndian.AppendUint32(pDone, 1)
					out = appendWlMsg(out, cbID, 0, pDone) // wl_callback.done
					pDel = binary.LittleEndian.AppendUint32(pDel, cbID)
					out = appendWlMsg(out, 1, 1, pDel) // wl_display.delete_id

				case objID == 1 && opcode == 1: // wl_display.get_registry(reg)
					regID = binary.LittleEndian.Uint32(payload[0:4])
					out = emitGlobal(out, 4, core.SeatInterface.Name, 7)
					out = emitGlobal(out, 38, wlr.DataControlManagerV1Interface.Name, 2)
					out = emitGlobal(out, 55, wp.DataControlManagerV1Interface.Name, 1)

				case regID != 0 && objID == regID && opcode == 0: // wl_registry.bind(name, iface, ver, newID)
					name := binary.LittleEndian.Uint32(payload[0:4])
					strLen := int(binary.LittleEndian.Uint32(payload[4:8]))
					padded := (strLen + 3) &^ 3
					off := 8 + padded + 4
					if off+4 <= len(payload) {
						newID := binary.LittleEndian.Uint32(payload[off : off+4])
						switch name {
						case 38:
							wlrMgrID = newID
						case 55:
							extMgrID = newID
						}
					}

				case wlrMgrID != 0 && objID == wlrMgrID && opcode == 1: // zwlr.get_data_device(id, seat)
					wlrDevID = binary.LittleEndian.Uint32(payload[0:4])
					stats.wlrDevCreated.Add(1)
					out = emitOffer(out, wlrDevID, 1, "text/plain")
					out = emitOffer(out, wlrDevID, 3, "text/plain")

				case wlrDevID != 0 && objID == wlrDevID && opcode == 1: // zwlr_dev.destroy()
					stats.wlrDevDestroyed.Add(1)
					var pDel []byte
					pDel = binary.LittleEndian.AppendUint32(pDel, wlrDevID)
					out = appendWlMsg(out, 1, 1, pDel)

				case extMgrID != 0 && objID == extMgrID && opcode == 1: // ext.get_data_device(id, seat)
					extDevID := binary.LittleEndian.Uint32(payload[0:4])
					stats.extDevCreated.Add(1)
					out = emitOffer(out, extDevID, 1, "text/plain;charset=utf-8")
				}
			}
			if len(out) > 0 && !send(out) {
				return
			}
		}
	}()
	return stats, done
}

func TestBindHyprlandSeatBeforeWlrBeforeExtDataControl(t *testing.T) {
	backends := []struct {
		name    string
		connect func(fd int) (wlx.Transport, error)
	}{
		{"wire", func(fd int) (wlx.Transport, error) { return wire.ConnectFD(fd) }},
		{"sys", func(fd int) (wlx.Transport, error) { return sys.ConnectFD(fd) }},
	}

	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				t.Fatalf("Socketpair: %v", err)
			}
			stats, done := startFakeHyprlandServer(t, fds[1])

			conn, err := b.connect(fds[0])
			if err != nil {
				unix.Close(fds[0])
				<-done
				if b.name == "sys" {
					t.Skipf("libwayland-client unavailable: %v", err)
				}
				t.Fatalf("ConnectFD: %v", err)
			}

			dev := data.New(conn, data.Handler{})
			seats := seat.New(conn, seat.Handler{
				OnSeat: func(s core.Seat) {
					dev.BindSeat(s)
				},
			})

			_, err = globals.Bind(conn, seats, dev)
			dev.Close()
			_ = conn.Close()
			<-done

			if err != nil {
				t.Fatalf("globals.Bind failed on Hyprland global order: %v", err)
			}
			if got := stats.wlrDevCreated.Load(); got != 0 {
				t.Fatalf("zwlr_data_control_device_v1 created %d times, want 0 (ext must win without creating/destroying wlr)", got)
			}
			if got := stats.extDevCreated.Load(); got != 1 {
				t.Fatalf("ext_data_control_device_v1 created %d times, want 1", got)
			}
		})
	}
}

func TestStandaloneDataDeviceDoesNotDestroyLiveWlrOnLateExt(t *testing.T) {
	backends := []struct {
		name    string
		connect func(fd int) (wlx.Transport, error)
	}{
		{"wire", func(fd int) (wlx.Transport, error) { return wire.ConnectFD(fd) }},
		{"sys", func(fd int) (wlx.Transport, error) { return sys.ConnectFD(fd) }},
	}

	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				t.Fatalf("Socketpair: %v", err)
			}
			stats, done := startFakeHyprlandServer(t, fds[1])

			conn, err := b.connect(fds[0])
			if err != nil {
				unix.Close(fds[0])
				<-done
				if b.name == "sys" {
					t.Skipf("libwayland-client unavailable: %v", err)
				}
				t.Fatalf("ConnectFD: %v", err)
			}

			dev := data.New(conn, data.Handler{})
			seats := seat.New(conn, seat.Handler{
				OnSeat: func(s core.Seat) {
					dev.BindSeat(s)
				},
			})

			disp := core.DisplayFromObject(conn.Display())
			reg, err := disp.GetRegistry()
			if err != nil {
				t.Fatalf("GetRegistry: %v", err)
			}
			// Naive immediate listener without globals.Bind: seat -> wlr -> ext.
			reg.SetListener(core.RegistryListener{
				Global: func(name uint32, iface string, ver uint32) {
					if seats.HandleGlobal(reg, name, iface, ver) {
						return
					}
					dev.HandleGlobal(reg, name, iface, ver)
				},
			})

			var rtErr error
			for range 2 {
				if err := conn.Roundtrip(); err != nil {
					rtErr = err
					break
				}
			}
			hasDC := dev.HasDataControl()
			hasSel := dev.Selection() != nil
			dev.Close()
			_ = conn.Close()
			<-done

			if rtErr != nil {
				t.Fatalf("Roundtrip failed when seat arrived before wlr and ext: %v", rtErr)
			}
			if !hasDC || !hasSel {
				t.Fatalf("expected active data control with selection, got hasDC=%v hasSel=%v", hasDC, hasSel)
			}
			if got := stats.wlrDevCreated.Load(); got != 1 {
				t.Fatalf("wlrDevCreated = %d, want 1", got)
			}
			if got := stats.extDevCreated.Load(); got != 0 {
				t.Fatalf("extDevCreated = %d, want 0 (must not hot-swap live wlrDev)", got)
			}
		})
	}
}
