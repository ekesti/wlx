//go:build linux && (amd64 || arm64)

package xkb_test

import (
	"strings"
	"testing"

	"github.com/ekesti/wlx/xkb"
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
