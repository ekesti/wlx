//go:build linux && (amd64 || arm64)

// Package xkb provides a CGO_ENABLED=0 libxkbcommon.so.0 wrapper via purego for
// decoding Wayland wl_keyboard keymaps, tracking modifier state, and translating
// Linux evdev keycodes into XKB keysyms and UTF-8 text.
package xkb

import (
	"fmt"
	"os"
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

// ComposeStatus describes the result of feeding a keysym into the XKB compose
// state machine (dead keys and Compose sequences).
type ComposeStatus uint8

const (
	ComposeNothing ComposeStatus = iota
	ComposeComposing
	ComposeComposed
	ComposeCancelled
)

const (
	xkbComposeFeedIgnored  uint32 = 0
	xkbComposeFeedAccepted uint32 = 1

	xkbComposeStatusNothing   uint32 = 0
	xkbComposeStatusComposing uint32 = 1
	xkbComposeStatusComposed  uint32 = 2
	xkbComposeStatusCancelled uint32 = 3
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

	hasCompose            bool
	composeTableNewLocale func(ctx uintptr, locale *byte, flags uint32) uintptr
	composeTableUnref     func(table uintptr)
	composeStateNew       func(table uintptr, flags uint32) uintptr
	composeStateUnref     func(state uintptr)
	composeStateFeed      func(state uintptr, sym uint32) uint32
	composeStateGetStatus func(state uintptr) uint32
	composeStateGetUTF8   func(state uintptr, buf *byte, size uintptr) int32
	composeStateGetOneSym func(state uintptr) uint32
	composeStateReset     func(state uintptr)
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

		loadOptionalCompose(x, h)
		libInst = x
	})
	return libInst, libErr
}

func loadOptionalCompose(x *xkbLib, h uintptr) {
	syms := []struct {
		fn   any
		name string
	}{
		{&x.composeTableNewLocale, "xkb_compose_table_new_from_locale"},
		{&x.composeTableUnref, "xkb_compose_table_unref"},
		{&x.composeStateNew, "xkb_compose_state_new"},
		{&x.composeStateUnref, "xkb_compose_state_unref"},
		{&x.composeStateFeed, "xkb_compose_state_feed"},
		{&x.composeStateGetStatus, "xkb_compose_state_get_status"},
		{&x.composeStateGetUTF8, "xkb_compose_state_get_utf8"},
		{&x.composeStateGetOneSym, "xkb_compose_state_get_one_sym"},
		{&x.composeStateReset, "xkb_compose_state_reset"},
	}
	addrs := make([]uintptr, len(syms))
	for i, s := range syms {
		addr, err := purego.Dlsym(h, s.name)
		if err != nil || addr == 0 {
			return
		}
		addrs[i] = addr
	}
	for i, s := range syms {
		purego.RegisterFunc(s.fn, addrs[i])
	}
	x.hasCompose = true
}

func composeLocaleCandidates() []string {
	var out []string
	add := func(loc string) {
		if loc == "" {
			return
		}
		for _, existing := range out {
			if existing == loc {
				return
			}
		}
		out = append(out, loc)
	}
	for _, key := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := os.Getenv(key); v != "" {
			add(v)
			break
		}
	}
	add("C.UTF-8")
	add("en_US.UTF-8")
	add("C")
	return out
}

// State owns an xkb_context, active xkb_keymap, xkb_state, and optional compose state.
type State struct {
	lib          *xkbLib
	ctx          uintptr
	keymap       uintptr
	state        uintptr
	composeTable uintptr
	composeState uintptr
}

// New initializes a new XKB context using libxkbcommon.so.0, opportunistically
// initializing locale-based Compose / dead-key state when available.
func New() (*State, error) {
	lib, err := loadLib()
	if err != nil {
		return nil, err
	}
	ctx := lib.contextNew(0)
	if ctx == 0 {
		return nil, fmt.Errorf("wlx/xkb: xkb_context_new failed")
	}
	s := &State{lib: lib, ctx: ctx}
	s.initCompose()
	return s, nil
}

func (s *State) initCompose() {
	if !s.lib.hasCompose || s.ctx == 0 {
		return
	}
	for _, loc := range composeLocaleCandidates() {
		cLoc := cstring(loc)
		table := s.lib.composeTableNewLocale(s.ctx, &cLoc[0], 0)
		runtime.KeepAlive(cLoc)
		if table == 0 {
			continue
		}
		st := s.lib.composeStateNew(table, 0)
		if st == 0 {
			s.lib.composeTableUnref(table)
			continue
		}
		s.composeTable = table
		s.composeState = st
		return
	}
}

// Close releases the underlying compose state/table, xkb_state, xkb_keymap, and xkb_context.
func (s *State) Close() {
	if s == nil || s.lib == nil {
		return
	}
	if s.composeState != 0 {
		s.lib.composeStateUnref(s.composeState)
		s.composeState = 0
	}
	if s.composeTable != 0 {
		s.lib.composeTableUnref(s.composeTable)
		s.composeTable = 0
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

// HasCompose reports whether locale XKB Compose / dead-key translation is active.
func (s *State) HasCompose() bool {
	return s != nil && s.composeState != 0
}

func (s *State) clearKeymap() {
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
	s.ResetCompose()
}

// SetKeymap compiles a Wayland XKB_KEYMAP_FORMAT_TEXT_V1 keymap buffer (such as
// the slice delivered by seat.Handler.KeyboardKeymap) and resets active state.
// Passing an empty/nil buffer (e.g. WL_KEYBOARD_KEYMAP_FORMAT_NO_KEYMAP) or an
// invalid keymap always clears any previously installed keymap and compose state.
func (s *State) SetKeymap(raw []byte) {
	_ = s.SetKeymapErr(raw)
}

// SetKeymapErr compiles raw as an XKB_KEYMAP_FORMAT_TEXT_V1 keymap, clearing any
// previously installed keymap, state, and compose sequence first. Passing an
// empty buffer clears the keymap and returns nil.
func (s *State) SetKeymapErr(raw []byte) error {
	if s == nil || s.lib == nil || s.ctx == 0 {
		if len(raw) == 0 {
			return nil
		}
		return fmt.Errorf("wlx/xkb: state is closed")
	}
	s.clearKeymap()
	if len(raw) == 0 {
		return nil
	}
	buf := raw
	if buf[len(buf)-1] != 0 {
		buf = append(append([]byte(nil), raw...), 0)
	}
	const formatTextV1 = 1
	km := s.lib.keymapNewFromStr(s.ctx, &buf[0], formatTextV1, 0)
	runtime.KeepAlive(buf)
	if km == 0 {
		return fmt.Errorf("wlx/xkb: xkb_keymap_new_from_string failed")
	}
	st := s.lib.stateNew(km)
	if st == 0 {
		s.lib.keymapUnref(km)
		return fmt.Errorf("wlx/xkb: xkb_state_new failed")
	}
	s.keymap = km
	s.state = st
	return nil
}

// ResetCompose clears any in-progress XKB Compose / dead-key sequence.
func (s *State) ResetCompose() {
	if s == nil || s.lib == nil || s.composeState == 0 {
		return
	}
	s.lib.composeStateReset(s.composeState)
}

// ComposeFeed feeds an XKB keysym into the compose state machine.
// Modifier keysyms and other ignored keysyms return ComposeNothing without
// disrupting an active sequence. When a sequence completes or cancels, the
// compose state is reset after reading the result.
func (s *State) ComposeFeed(sym uint32) (status ComposeStatus, text string, composedSym uint32) {
	if s == nil || s.lib == nil || s.composeState == 0 || sym == 0 {
		return ComposeNothing, "", 0
	}
	if s.lib.composeStateFeed(s.composeState, sym) == xkbComposeFeedIgnored {
		return ComposeNothing, "", 0
	}
	switch s.lib.composeStateGetStatus(s.composeState) {
	case xkbComposeStatusComposing:
		return ComposeComposing, "", 0
	case xkbComposeStatusComposed:
		var buf [32]byte
		n := int(s.lib.composeStateGetUTF8(s.composeState, &buf[0], uintptr(len(buf))))
		if n > 0 {
			if n < len(buf) {
				text = string(buf[:n])
			} else {
				big := make([]byte, n+1)
				written := int(s.lib.composeStateGetUTF8(s.composeState, &big[0], uintptr(len(big))))
				if written > 0 && written < len(big) {
					text = string(big[:written])
				}
			}
		}
		composedSym = s.lib.composeStateGetOneSym(s.composeState)
		s.lib.composeStateReset(s.composeState)
		return ComposeComposed, text, composedSym
	case xkbComposeStatusCancelled:
		s.lib.composeStateReset(s.composeState)
		return ComposeCancelled, "", 0
	default:
		return ComposeNothing, "", 0
	}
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
