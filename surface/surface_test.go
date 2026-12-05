//go:build linux

package surface_test

import (
	"encoding/binary"
	"testing"

	"github.com/ekesti/wlx/proto/xdg"
	"github.com/ekesti/wlx/surface"
)

func TestDecodeToplevelStates(t *testing.T) {
	var raw []byte
	for _, v := range []uint32{
		xdg.ToplevelStateMaximized,
		xdg.ToplevelStateActivated,
		xdg.ToplevelStateTiledLeft,
		xdg.ToplevelStateSuspended,
	} {
		raw = binary.LittleEndian.AppendUint32(raw, v)
	}
	st := surface.DecodeToplevelStates(raw)
	if !st.Maximized || !st.Activated || !st.Tiled || !st.Suspended || st.Fullscreen || st.Resizing {
		t.Fatalf("DecodeToplevelStates = %+v", st)
	}
}
