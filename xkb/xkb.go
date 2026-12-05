//go:build linux && (amd64 || arm64)

// Package xkb provides a CGO_ENABLED=0 libxkbcommon.so.0 wrapper via purego for
// decoding Wayland wl_keyboard keymaps, tracking modifier state, and translating
// Linux evdev keycodes into XKB keysyms and UTF-8 text.
package xkb

import (
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Modifiers represents active effective XKB keyboard modifiers.
type Modifiers uint8

const (
	ModShift Modifiers = 1 << iota
	ModCtrl
	ModAlt
	ModSuper
)

type xkbLib struct {
	contextNew        func(flags uint32) uintptr
	contextUnref      func(ctx uintptr)
	keymapNewFromStr  func(ctx uintptr, str *byte, format, flags uint32) uintptr
	keymapUnref       func(km uintptr)
	keymapKeyRepeats  func(km uintptr, key uint32) int32
	keymapSymsByLevel func(km uintptr, key, layout, level uint32, symsOut *uintptr) int32
	stateNew          func(km uintptr) uintptr
	stateUnref        func(st uintptr)
	stateUpdateMask   func(st uintptr, dep, lat, lock, depL, latL, lockL uint32) uint32
	stateGetOneSym    func(st uintptr, key uint32) uint32
	stateGetLayout    func(st uintptr, key uint32) uint32
	stateGetUTF8      func(st uintptr, key uint32, buf *byte, size uintptr) int32
	stateModActive    func(st uintptr, name *byte, typ uint32) int32
	keysymToUTF32     func(sym uint32) uint32
}

var (
	libOnce sync.Once
	libInst *xkbLib
	libErr  error

	modNameShift   = cstring("Shift")
	modNameControl = cstring("Control")
	modNameAlt     = cstring("Mod1")
	modNameSuper   = cstring("Mod4")
)

func loadLib() (*xkbLib, error) {
	libOnce.Do(func() {
		var h uintptr
		var err error
		for _, name := range []string{"libxkbcommon.so.0", "libxkbcommon.so"} {
			if h, err = purego.Dlopen(name, purego.RTLD_NOW); err == nil {
				break
			}
		}
		if err != nil {
			libErr = fmt.Errorf("wlx/xkb: cannot load libxkbcommon.so.0: %w", err)
			return
		}
		x := &xkbLib{}
		purego.RegisterLibFunc(&x.contextNew, h, "xkb_context_new")
		purego.RegisterLibFunc(&x.contextUnref, h, "xkb_context_unref")
		purego.RegisterLibFunc(&x.keymapNewFromStr, h, "xkb_keymap_new_from_string")
		purego.RegisterLibFunc(&x.keymapUnref, h, "xkb_keymap_unref")
		purego.RegisterLibFunc(&x.keymapKeyRepeats, h, "xkb_keymap_key_repeats")
		purego.RegisterLibFunc(&x.keymapSymsByLevel, h, "xkb_keymap_key_get_syms_by_level")
		purego.RegisterLibFunc(&x.stateNew, h, "xkb_state_new")
		purego.RegisterLibFunc(&x.stateUnref, h, "xkb_state_unref")
		purego.RegisterLibFunc(&x.stateUpdateMask, h, "xkb_state_update_mask")
		purego.RegisterLibFunc(&x.stateGetOneSym, h, "xkb_state_key_get_one_sym")
		purego.RegisterLibFunc(&x.stateGetLayout, h, "xkb_state_key_get_layout")
		purego.RegisterLibFunc(&x.stateGetUTF8, h, "xkb_state_key_get_utf8")
		purego.RegisterLibFunc(&x.stateModActive, h, "xkb_state_mod_name_is_active")
		purego.RegisterLibFunc(&x.keysymToUTF32, h, "xkb_keysym_to_utf32")
		libInst = x
	})
	return libInst, libErr
}

// State owns an xkb_context, active xkb_keymap, and xkb_state.
type State struct {
	lib    *xkbLib
	ctx    uintptr
	keymap uintptr
	state  uintptr
}

// New initializes a new XKB context using libxkbcommon.so.0.
func New() (*State, error) {
	lib, err := loadLib()
	if err != nil {
		return nil, err
	}
	ctx := lib.contextNew(0)
	if ctx == 0 {
		return nil, fmt.Errorf("wlx/xkb: xkb_context_new failed")
	}
	return &State{lib: lib, ctx: ctx}, nil
}

// Close releases the underlying xkb_state, xkb_keymap, and xkb_context.
func (s *State) Close() {
	if s == nil || s.lib == nil {
		return
	}
	if s.state != 0 {
		s.lib.stateUnref(s.state)
		s.state = 0
	}
	if s.keymap != 0 {
		s.lib.keymapUnref(s.keymap)
		s.keymap = 0
	}
	if s.ctx != 0 {
		s.lib.contextUnref(s.ctx)
		s.ctx = 0
	}
}

// Ready reports whether a valid keymap and state are currently installed.
func (s *State) Ready() bool {
	return s != nil && s.state != 0
}

// SetKeymap compiles a Wayland XKB_KEYMAP_FORMAT_TEXT_V1 keymap buffer (such as
// the slice delivered by seat.Handler.KeyboardKeymap) and resets active state.
func (s *State) SetKeymap(raw []byte) {
	if s == nil || s.lib == nil || s.ctx == 0 || len(raw) == 0 {
		return
	}
	buf := raw
	if buf[len(buf)-1] != 0 {
		buf = append(append([]byte(nil), raw...), 0)
	}
	const formatTextV1 = 1
	km := s.lib.keymapNewFromStr(s.ctx, &buf[0], formatTextV1, 0)
	runtime.KeepAlive(buf)
	if km == 0 {
		return
	}
	st := s.lib.stateNew(km)
	if st == 0 {
		s.lib.keymapUnref(km)
		return
	}
	if s.state != 0 {
		s.lib.stateUnref(s.state)
	}
	if s.keymap != 0 {
		s.lib.keymapUnref(s.keymap)
	}
	s.keymap = km
	s.state = st
}

// UpdateModifiers applies a wl_keyboard.modifiers update to the XKB state.
func (s *State) UpdateModifiers(depressed, latched, locked, group uint32) {
	if s == nil || s.state == 0 {
		return
	}
	s.lib.stateUpdateMask(s.state, depressed, latched, locked, 0, 0, group)
}

// Modifiers returns the currently effective Shift/Ctrl/Alt/Super modifiers.
func (s *State) Modifiers() Modifiers {
	if s == nil || s.state == 0 {
		return 0
	}
	const effective = 8 // XKB_STATE_MODS_EFFECTIVE
	var m Modifiers
	if s.lib.stateModActive(s.state, &modNameShift[0], effective) > 0 {
		m |= ModShift
	}
	if s.lib.stateModActive(s.state, &modNameControl[0], effective) > 0 {
		m |= ModCtrl
	}
	if s.lib.stateModActive(s.state, &modNameAlt[0], effective) > 0 {
		m |= ModAlt
	}
	if s.lib.stateModActive(s.state, &modNameSuper[0], effective) > 0 {
		m |= ModSuper
	}
	return m
}

// KeyRepeats reports whether the Linux evdev keycode should repeat when held.
// Defaults to true when no keymap is installed.
func (s *State) KeyRepeats(evdevKey uint32) bool {
	if s == nil || s.keymap == 0 {
		return true
	}
	return s.lib.keymapKeyRepeats(s.keymap, evdevKey+8) != 0
}

// KeySym returns the translated XKB keysym for a Linux evdev keycode.
func (s *State) KeySym(evdevKey uint32) uint32 {
	if s == nil || s.state == 0 {
		return 0
	}
	return s.lib.stateGetOneSym(s.state, evdevKey+8)
}

// BaseKeySym returns the unshifted (level 0) XKB keysym on the active layout
// for evdevKey, useful for matching shifted shortcuts like Shift+/ or Ctrl+Shift+=.
func (s *State) BaseKeySym(evdevKey uint32) uint32 {
	if s == nil || s.state == 0 || s.keymap == 0 {
		return 0
	}
	xkbCode := evdevKey + 8
	layout := s.lib.stateGetLayout(s.state, xkbCode)
	if layout == ^uint32(0) {
		return 0
	}
	var symsPtr uintptr
	if n := s.lib.keymapSymsByLevel(s.keymap, xkbCode, layout, 0, &symsPtr); n > 0 && symsPtr != 0 {
		return *(*uint32)(cptr(symsPtr))
	}
	return 0
}

// UTF8 returns the raw UTF-8 string produced by evdevKey under the current modifiers.
func (s *State) UTF8(evdevKey uint32) string {
	if s == nil || s.state == 0 {
		return ""
	}
	xkbCode := evdevKey + 8
	var buf [32]byte
	n := int(s.lib.stateGetUTF8(s.state, xkbCode, &buf[0], uintptr(len(buf))))
	if n <= 0 {
		return ""
	}
	if n < len(buf) {
		return string(buf[:n])
	}
	big := make([]byte, n+1)
	written := int(s.lib.stateGetUTF8(s.state, xkbCode, &big[0], uintptr(len(big))))
	if written <= 0 || written >= len(big) {
		return ""
	}
	return string(big[:written])
}

// KeySymToUTF32 converts an XKB keysym to its Unicode code point (0 if none).
func (s *State) KeySymToUTF32(sym uint32) rune {
	if s != nil && s.lib != nil {
		return rune(s.lib.keysymToUTF32(sym))
	}
	if sym >= 0x20 && sym <= 0x7e {
		return rune(sym)
	}
	return 0
}

func cptr(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

func cstring(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}
