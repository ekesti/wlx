//go:build linux && (amd64 || arm64)

package xkb_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ekesti.dev/wlx/xkb"
)

const minimalKeymap = `xkb_keymap {
	xkb_keycodes "evdev" {
		minimum = 8;
		maximum = 255;
		<AE01> = 10;
		<AC01> = 38;
		<LFSH> = 50;
		<LCTL> = 37;
	};
	xkb_types "basic" {
		type "ONE_LEVEL" {
			modifiers = none;
			level_name[Level1] = "Any";
		};
		type "TWO_LEVEL" {
			modifiers = Shift;
			map[Shift] = Level2;
			level_name[Level1] = "Base";
			level_name[Level2] = "Shift";
		};
		type "ALPHABETIC" {
			modifiers = Shift;
			map[Shift] = Level2;
			level_name[Level1] = "Base";
			level_name[Level2] = "Shift";
		};
	};
	xkb_compatibility "basic" {
		interpret Any+AnyOf(all) { action= SetMods(modifiers=modMapMods); };
	};
	xkb_symbols "basic" {
		key <AE01> { type="TWO_LEVEL", [ 1, exclam ] };
		key <AC01> { type="ALPHABETIC", [ a, A ] };
		key <LFSH> { type="ONE_LEVEL", [ Shift_L ] };
		key <LCTL> { type="ONE_LEVEL", [ Control_L ] };
		modifier_map Shift { <LFSH> };
		modifier_map Control { <LCTL> };
	};
};`

func TestXKBKeymapTranslateAndModifiers(t *testing.T) {
	st, err := xkb.New()
	if err != nil {
		t.Skipf("libxkbcommon not available: %v", err)
	}
	defer st.Close()

	if st.Ready() {
		t.Fatal("Ready() = true before SetKeymap")
	}
	st.SetKeymap([]byte(minimalKeymap))
	if !st.Ready() {
		t.Fatal("Ready() = false after SetKeymap")
	}

	// Evdev 30 = 'a' (xkb 38 = <AC01>), evdev 2 = '1' (xkb 10 = <AE01>).
	if sym := st.KeySym(30); sym != 'a' {
		t.Fatalf("KeySym(30) = %#x, want 'a'", sym)
	}
	if txt := st.UTF8(30); txt != "a" {
		t.Fatalf("UTF8(30) = %q, want %q", txt, "a")
	}
	if !st.KeyRepeats(30) {
		t.Fatal("KeyRepeats(30) = false, want true")
	}
	if got := st.KeySymToUTF32('a'); got != 'a' {
		t.Fatalf("KeySymToUTF32('a') = %q, want 'a'", got)
	}

	// Depress Shift (bit 0).
	st.UpdateModifiers(1, 0, 0, 0)
	if mods := st.Modifiers(); mods != xkb.ModShift {
		t.Fatalf("Modifiers() = %v, want ModShift", mods)
	}
	if sym := st.KeySym(2); sym != '!' {
		t.Fatalf("Shift+1 KeySym = %#x, want '!'", sym)
	}
	if base := st.BaseKeySym(2); base != '1' {
		t.Fatalf("Shift+1 BaseKeySym = %#x, want '1'", base)
	}
	if txt := st.UTF8(2); txt != "!" {
		t.Fatalf("Shift+1 UTF8 = %q, want %q", txt, "!")
	}

	// Verify multi-symbol UTF-8 outputs exceeding the 32-byte stack buffer (9 emojis = 36 bytes).
	longKM := strings.Replace(minimalKeymap, "[ a, A ]", "[ { U1F600, U1F600, U1F600, U1F600, U1F600, U1F600, U1F600, U1F600, U1F600 }, A ]", 1)
	st.SetKeymap([]byte(longKM))
	st.UpdateModifiers(0, 0, 0, 0)
	wantEmoji := strings.Repeat("😀", 9)
	if got := st.UTF8(30); got != wantEmoji {
		t.Fatalf("long UTF8(30) = %q (len=%d), want %q (len=%d)", got, len(got), wantEmoji, len(wantEmoji))
	}
}

func TestXKBSetKeymapClearsPreviousStateOnEmptyOrInvalid(t *testing.T) {
	st, err := xkb.New()
	if err != nil {
		t.Skipf("libxkbcommon not available: %v", err)
	}
	defer st.Close()

	if err := st.SetKeymapErr([]byte(minimalKeymap)); err != nil {
		t.Fatalf("SetKeymapErr valid: %v", err)
	}
	if !st.Ready() || st.KeySym(30) != 'a' {
		t.Fatalf("expected valid keymap installed: ready=%v sym=%#x", st.Ready(), st.KeySym(30))
	}

	// Empty keymap (NO_KEYMAP) must clear previous keymap and return nil error.
	if err := st.SetKeymapErr(nil); err != nil {
		t.Fatalf("SetKeymapErr(nil) = %v, want nil", err)
	}
	if st.Ready() || st.KeySym(30) != 0 || st.UTF8(30) != "" {
		t.Fatalf("NO_KEYMAP retained stale keymap: ready=%v sym=%#x utf8=%q", st.Ready(), st.KeySym(30), st.UTF8(30))
	}

	// Reinstall valid keymap, then supply malformed keymap: must return error AND clear previous state.
	st.SetKeymap([]byte(minimalKeymap))
	if !st.Ready() {
		t.Fatal("reinstall valid keymap failed")
	}
	if err := st.SetKeymapErr([]byte("not a valid xkb_keymap")); err == nil {
		t.Fatal("SetKeymapErr invalid unexpectedly succeeded")
	}
	if st.Ready() || st.KeySym(30) != 0 || st.UTF8(30) != "" {
		t.Fatalf("invalid keymap retained stale layout: ready=%v sym=%#x utf8=%q", st.Ready(), st.KeySym(30), st.UTF8(30))
	}
}

func TestXKBComposeDeadKeysCancelAndReset(t *testing.T) {
	composePath := filepath.Join(t.TempDir(), "Compose")
	const composeTable = `
<dead_acute> <a> : "á" aacute
<dead_acute> <A> : "Á" Aacute
<Multi_key> <e> <q> : "=" equal
`
	if err := os.WriteFile(composePath, []byte(composeTable), 0o600); err != nil {
		t.Fatalf("WriteFile compose: %v", err)
	}
	t.Setenv("XCOMPOSEFILE", composePath)

	st, err := xkb.New()
	if err != nil {
		t.Skipf("libxkbcommon not available: %v", err)
	}
	defer st.Close()
	if !st.HasCompose() {
		t.Skip("libxkbcommon compose table unavailable in this environment")
	}

	const (
		symDeadAcute uint32 = 0xfe51
		symShiftL    uint32 = 0xffe1
		symMultiKey  uint32 = 0xff20
		symAacute    uint32 = 0x00c1
	)

	// 1. Dead key + Shift (ignored modifier) + 'A' -> composed "Á".
	if status, text, sym := st.ComposeFeed(symDeadAcute); status != xkb.ComposeComposing || text != "" || sym != 0 {
		t.Fatalf("feed dead_acute = (%v, %q, %#x), want ComposeComposing", status, text, sym)
	}
	if status, text, sym := st.ComposeFeed(symShiftL); status != xkb.ComposeNothing || text != "" || sym != 0 {
		t.Fatalf("feed Shift_L mid-sequence = (%v, %q, %#x), want ComposeNothing", status, text, sym)
	}
	if status, text, sym := st.ComposeFeed('A'); status != xkb.ComposeComposed || text != "Á" || sym != symAacute {
		t.Fatalf("feed 'A' = (%v, %q, %#x), want (ComposeComposed, %q, %#x)", status, text, sym, "Á", symAacute)
	}
	// Modifier after completion must NOT replay the previous composed result.
	if status, text, sym := st.ComposeFeed(symShiftL); status != xkb.ComposeNothing || text != "" || sym != 0 {
		t.Fatalf("feed Shift_L post-compose = (%v, %q, %#x), want ComposeNothing", status, text, sym)
	}

	// 2. Unmatched keysym cancels sequence cleanly.
	if status, _, _ := st.ComposeFeed(symDeadAcute); status != xkb.ComposeComposing {
		t.Fatalf("feed dead_acute 2 = %v, want ComposeComposing", status)
	}
	if status, text, sym := st.ComposeFeed('b'); status != xkb.ComposeCancelled || text != "" || sym != 0 {
		t.Fatalf("feed 'b' = (%v, %q, %#x), want ComposeCancelled", status, text, sym)
	}

	// 3. Multi_key 3-step sequence.
	if status, _, _ := st.ComposeFeed(symMultiKey); status != xkb.ComposeComposing {
		t.Fatalf("feed Multi_key = %v, want ComposeComposing", status)
	}
	if status, _, _ := st.ComposeFeed('e'); status != xkb.ComposeComposing {
		t.Fatalf("feed 'e' = %v, want ComposeComposing", status)
	}
	if status, text, sym := st.ComposeFeed('q'); status != xkb.ComposeComposed || text != "=" || sym != '=' {
		t.Fatalf("feed 'q' = (%v, %q, %#x), want (ComposeComposed, \"=\", '=')", status, text, sym)
	}

	// 4. ResetCompose discards in-progress dead key.
	if status, _, _ := st.ComposeFeed(symDeadAcute); status != xkb.ComposeComposing {
		t.Fatalf("feed dead_acute before reset = %v", status)
	}
	st.ResetCompose()
	if status, text, _ := st.ComposeFeed('a'); status != xkb.ComposeNothing || text != "" {
		t.Fatalf("after ResetCompose feed 'a' = (%v, %q), want ComposeNothing", status, text)
	}

	// 5. SetKeymap automatically resets in-progress compose sequence.
	if status, _, _ := st.ComposeFeed(symDeadAcute); status != xkb.ComposeComposing {
		t.Fatalf("feed dead_acute before SetKeymap = %v", status)
	}
	st.SetKeymap([]byte(minimalKeymap))
	if status, text, _ := st.ComposeFeed('a'); status != xkb.ComposeNothing || text != "" {
		t.Fatalf("after SetKeymap feed 'a' = (%v, %q), want ComposeNothing", status, text)
	}
}
