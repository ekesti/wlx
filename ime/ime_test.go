//go:build linux

package ime_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ekesti/wlx/ime"
)

func TestClampSurroundingTextUTF8Safe(t *testing.T) {
	// 2000 CJK runes = 6000 UTF-8 bytes (> 4000-byte protocol limit).
	long := strings.Repeat("你", 2000)
	got, cur, anc := ime.ClampSurroundingText(long, 3000, 3003)
	if len(got) > ime.MaxSurroundingBytes {
		t.Fatalf("clamped len = %d, want <= %d", len(got), ime.MaxSurroundingBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatal("clamped surrounding text split a UTF-8 rune")
	}
	if cur < 0 || cur > len(got) || anc < 0 || anc > len(got) || anc-cur != 3 {
		t.Fatalf("adjusted offsets = (cur=%d, anc=%d) for len=%d", cur, anc, len(got))
	}

	short, sc, sa := ime.ClampSurroundingText("你好世界", 6, 6)
	if short != "你好世界" || sc != 6 || sa != 6 {
		t.Fatalf("short clamp = (%q, %d, %d)", short, sc, sa)
	}
}
