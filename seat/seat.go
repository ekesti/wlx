//go:build linux

// Package seat manages Wayland wl_seat capability hotplug (pointer, keyboard,
// touch), wp_cursor_shape_v1 cursor updates, wl_pointer scroll-frame
// aggregation, and wl_keyboard XKB keymap mmap handling.
package seat

import (
	"encoding/binary"
	"errors"
	"time"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"golang.org/x/sys/unix"
)

// AxisFrame aggregates all scroll events accumulated within a single
// wl_pointer.frame (or a standalone wl_pointer.axis on wl_pointer v < 5).
type AxisFrame struct {
	HasAxis   bool
	DX, DY    float64
	DiscreteX int32
	DiscreteY int32
	Value120X int32
	Value120Y int32
	HasSource bool
	Source    uint32
	StopX     bool
	StopY     bool
}

// AnyStop reports whether either axis reported wl_pointer.axis_stop in this frame.
func (f AxisFrame) AnyStop() bool { return f.StopX || f.StopY }

// IsPrecise reports whether the scroll source is continuous/finger (touchpad).
func (f AxisFrame) IsPrecise() bool {
	return f.HasSource && (f.Source == core.PointerAxisSourceFinger || f.Source == core.PointerAxisSourceContinuous)
}

// Handler receives normalized Wayland seat, pointer, keyboard, and touch events.
// Every callback is optional.
type Handler struct {
	OnSeat         func(seat core.Seat)
	OnCapabilities func(caps uint32)

	PointerEnter  func(serial uint32, surface core.Surface, x, y float64)
	PointerLeave  func(serial uint32, surface core.Surface)
	PointerMotion func(time uint32, x, y float64)
	PointerButton func(serial, time, button uint32, pressed bool)
	PointerAxis   func(frame AxisFrame)

	KeyboardKeymap     func(keymap []byte)
	KeyboardEnter      func(serial uint32, surface core.Surface, keys []uint32)
	KeyboardLeave      func(serial uint32, surface core.Surface)
	KeyboardKey        func(serial, time, key uint32, pressed bool)
	KeyboardModifiers  func(serial, depressed, latched, locked, group uint32)
	KeyboardRepeatInfo func(rate int, delay time.Duration)

	TouchDown   func(serial, time uint32, surface core.Surface, slot int32, x, y float64)
	TouchUp     func(serial, time uint32, slot int32)
	TouchMotion func(time uint32, slot int32, x, y float64)
	TouchCancel func()
}

// Manager binds wl_seat and wp_cursor_shape_manager_v1 and manages hotplugged
// pointer, keyboard, and touch devices.
type Manager struct {
	conn           wlx.Transport
	handler        Handler
	seat           core.Seat
	caps           uint32
	pointer        core.Pointer
	keyboard       core.Keyboard
	touch          core.Touch
	cursorShapeMgr wp.CursorShapeManagerV1
	cursorShapeDev wp.CursorShapeDeviceV1
	axis           AxisFrame
}

// New creates a seat Manager attached to conn.
func New(conn wlx.Transport, handler Handler) *Manager {
	return &Manager{
		conn:    conn,
		handler: handler,
	}
}

// HandleGlobal binds the first wl_seat and wp_cursor_shape_manager_v1 from wl_registry.global.
// Returns true if the global was handled.
func (m *Manager) HandleGlobal(reg core.Registry, name uint32, iface string, ver uint32) bool {
	switch iface {
	case core.SeatInterface.Name:
		if !m.seat.IsZero() {
			return true
		}
		obj, err := reg.Bind(name, &core.SeatInterface, wlx.ClampVersion(m.conn, &core.SeatInterface, ver, 8))
		if err != nil {
			return true
		}
		m.BindSeat(core.SeatFromObject(obj))
		return true

	case wp.CursorShapeManagerV1Interface.Name:
		if !m.cursorShapeMgr.IsZero() {
			return true
		}
		obj, err := reg.Bind(name, &wp.CursorShapeManagerV1Interface, 1)
		if err != nil {
			return true
		}
		m.cursorShapeMgr = wp.CursorShapeManagerV1FromObject(obj)
		if !m.pointer.IsZero() && m.cursorShapeDev.IsZero() {
			m.cursorShapeDev, _ = m.cursorShapeMgr.GetPointer(m.pointer)
		}
		return true

	default:
		return false
	}
}

// BindSeat attaches an already-bound wl_seat to m.
func (m *Manager) BindSeat(s core.Seat) {
	if s.IsZero() {
		return
	}
	m.seat = s
	s.SetListener(core.SeatListener{
		Capabilities: func(caps uint32) {
			m.caps = caps
			m.updateDevices(caps)
			if m.handler.OnCapabilities != nil {
				m.handler.OnCapabilities(caps)
			}
		},
	})
	if m.handler.OnSeat != nil {
		m.handler.OnSeat(s)
	}
}

// Seat returns the bound wl_seat (zero if none bound yet).
func (m *Manager) Seat() core.Seat { return m.seat }

// Capabilities returns the last advertised wl_seat capability bitmask.
func (m *Manager) Capabilities() uint32 { return m.caps }

// HasPointer reports whether wl_pointer is currently bound.
func (m *Manager) HasPointer() bool { return !m.pointer.IsZero() }

// HasKeyboard reports whether wl_keyboard is currently bound.
func (m *Manager) HasKeyboard() bool { return !m.keyboard.IsZero() }

// HasTouch reports whether wl_touch is currently bound.
func (m *Manager) HasTouch() bool { return !m.touch.IsZero() }

// HasCursorShape reports whether wp_cursor_shape_manager_v1 is bound.
func (m *Manager) HasCursorShape() bool { return !m.cursorShapeMgr.IsZero() }

// HideCursor hides the pointer cursor by attaching a nil surface on wl_pointer.
func (m *Manager) HideCursor(enterSerial uint32) error {
	if m.pointer.IsZero() || enterSerial == 0 {
		return nil
	}
	if err := m.pointer.SetCursor(enterSerial, core.Surface{}, 0, 0); err != nil {
		return err
	}
	if m.conn != nil {
		if err := m.conn.TryFlush(); err != nil && !errors.Is(err, unix.EAGAIN) {
			return err
		}
	}
	return nil
}

// SetCursorShape updates the pointer cursor via wp_cursor_shape_device_v1.
func (m *Manager) SetCursorShape(enterSerial, shape uint32) error {
	if m.cursorShapeDev.IsZero() || enterSerial == 0 {
		return nil
	}
	if err := m.cursorShapeDev.SetShape(enterSerial, shape); err != nil {
		return err
	}
	if m.conn != nil {
		if err := m.conn.TryFlush(); err != nil && !errors.Is(err, unix.EAGAIN) {
			return err
		}
	}
	return nil
}

func (m *Manager) updateDevices(caps uint32) {
	if caps&core.SeatCapabilityPointer != 0 && m.pointer.IsZero() {
		if ptr, err := m.seat.GetPointer(); err == nil {
			m.pointer = ptr
			ptr.SetListener(core.PointerListener{
				Enter: func(serial uint32, surf core.Surface, sx, sy wlx.Fixed) {
					if m.handler.PointerEnter != nil {
						m.handler.PointerEnter(serial, surf, sx.Float64(), sy.Float64())
					}
				},
				Leave: func(serial uint32, surf core.Surface) {
					m.axis = AxisFrame{}
					if m.handler.PointerLeave != nil {
						m.handler.PointerLeave(serial, surf)
					}
				},
				Motion: func(ms uint32, sx, sy wlx.Fixed) {
					if m.handler.PointerMotion != nil {
						m.handler.PointerMotion(ms, sx.Float64(), sy.Float64())
					}
				},
				Button: func(serial, ms, button, state uint32) {
					if m.handler.PointerButton != nil {
						m.handler.PointerButton(serial, ms, button, state == core.PointerButtonStatePressed)
					}
				},
				Axis: func(_ uint32, axis uint32, val wlx.Fixed) {
					m.axis.HasAxis = true
					if axis == core.PointerAxisVerticalScroll {
						m.axis.DY += val.Float64()
					} else {
						m.axis.DX += val.Float64()
					}
					if m.pointer.Version() < 5 {
						m.flushAxis()
					}
				},
				Frame: m.flushAxis,
				AxisSource: func(src uint32) {
					m.axis.HasSource = true
					m.axis.Source = src
				},
				AxisStop: func(_ uint32, axis uint32) {
					if axis == core.PointerAxisVerticalScroll {
						m.axis.StopY = true
					} else {
						m.axis.StopX = true
					}
				},
				AxisDiscrete: func(axis uint32, discrete int32) {
					if discrete != 0 {
						m.axis.HasAxis = true
					}
					if axis == core.PointerAxisVerticalScroll {
						m.axis.DiscreteY += discrete
					} else {
						m.axis.DiscreteX += discrete
					}
				},
				AxisValue120: func(axis uint32, v120 int32) {
					if v120 != 0 {
						m.axis.HasAxis = true
					}
					if axis == core.PointerAxisVerticalScroll {
						m.axis.Value120Y += v120
					} else {
						m.axis.Value120X += v120
					}
				},
			})
			if !m.cursorShapeMgr.IsZero() {
				m.cursorShapeDev, _ = m.cursorShapeMgr.GetPointer(m.pointer)
			}
		}
	} else if caps&core.SeatCapabilityPointer == 0 && !m.pointer.IsZero() {
		if !m.cursorShapeDev.IsZero() {
			_ = m.cursorShapeDev.Destroy()
			m.cursorShapeDev = wp.CursorShapeDeviceV1{}
		}
		if m.pointer.Version() >= 3 {
			_ = m.pointer.Release()
		} else {
			m.pointer.DestroyProxy()
		}
		m.pointer = core.Pointer{}
		m.axis = AxisFrame{}
	}

	if caps&core.SeatCapabilityKeyboard != 0 && m.keyboard.IsZero() {
		if kbd, err := m.seat.GetKeyboard(); err == nil {
			m.keyboard = kbd
			kbd.SetListener(core.KeyboardListener{
				Keymap: func(format uint32, fd int, size uint32) {
					defer func() { _ = unix.Close(fd) }()
					if format != core.KeyboardKeymapFormatXkbV1 || size == 0 || m.handler.KeyboardKeymap == nil {
						return
					}
					mem, err := unix.Mmap(fd, 0, int(size), unix.PROT_READ, unix.MAP_PRIVATE)
					if err != nil {
						return
					}
					keymap := append([]byte(nil), mem...)
					_ = unix.Munmap(mem)
					m.handler.KeyboardKeymap(keymap)
				},
				Enter: func(serial uint32, surf core.Surface, rawKeys []byte) {
					if m.handler.KeyboardEnter == nil {
						return
					}
					var keys []uint32
					if n := len(rawKeys) / 4; n > 0 {
						keys = make([]uint32, n)
						for i := range n {
							keys[i] = binary.LittleEndian.Uint32(rawKeys[i*4:])
						}
					}
					m.handler.KeyboardEnter(serial, surf, keys)
				},
				Leave: func(serial uint32, surf core.Surface) {
					if m.handler.KeyboardLeave != nil {
						m.handler.KeyboardLeave(serial, surf)
					}
				},
				Key: func(serial, ms, key, state uint32) {
					if m.handler.KeyboardKey != nil {
						m.handler.KeyboardKey(serial, ms, key, state == core.KeyboardKeyStatePressed)
					}
				},
				Modifiers: func(serial, depressed, latched, locked, group uint32) {
					if m.handler.KeyboardModifiers != nil {
						m.handler.KeyboardModifiers(serial, depressed, latched, locked, group)
					}
				},
				RepeatInfo: func(rate, delay int32) {
					if m.handler.KeyboardRepeatInfo != nil {
						m.handler.KeyboardRepeatInfo(int(rate), time.Duration(delay)*time.Millisecond)
					}
				},
			})
		}
	} else if caps&core.SeatCapabilityKeyboard == 0 && !m.keyboard.IsZero() {
		if m.keyboard.Version() >= 3 {
			_ = m.keyboard.Release()
		} else {
			m.keyboard.DestroyProxy()
		}
		m.keyboard = core.Keyboard{}
	}

	if caps&core.SeatCapabilityTouch != 0 && m.touch.IsZero() {
		if tch, err := m.seat.GetTouch(); err == nil {
			m.touch = tch
			tch.SetListener(core.TouchListener{
				Down: func(serial, ms uint32, surf core.Surface, slot int32, fx, fy wlx.Fixed) {
					if m.handler.TouchDown != nil {
						m.handler.TouchDown(serial, ms, surf, slot, fx.Float64(), fy.Float64())
					}
				},
				Up: func(serial, ms uint32, slot int32) {
					if m.handler.TouchUp != nil {
						m.handler.TouchUp(serial, ms, slot)
					}
				},
				Motion: func(ms uint32, slot int32, fx, fy wlx.Fixed) {
					if m.handler.TouchMotion != nil {
						m.handler.TouchMotion(ms, slot, fx.Float64(), fy.Float64())
					}
				},
				Cancel: func() {
					if m.handler.TouchCancel != nil {
						m.handler.TouchCancel()
					}
				},
			})
		}
	} else if caps&core.SeatCapabilityTouch == 0 && !m.touch.IsZero() {
		if m.touch.Version() >= 3 {
			_ = m.touch.Release()
		} else {
			m.touch.DestroyProxy()
		}
		m.touch = core.Touch{}
	}
}

func (m *Manager) flushAxis() {
	f := m.axis
	m.axis = AxisFrame{}
	if !f.HasAxis && !f.AnyStop() && f.Value120X == 0 && f.Value120Y == 0 && f.DiscreteX == 0 && f.DiscreteY == 0 {
		return
	}
	if m.handler.PointerAxis != nil {
		m.handler.PointerAxis(f)
	}
}
