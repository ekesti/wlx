//go:build linux

// Package surface provides reusable helpers for wl_surface regions, viewport
// scaling, unmapping, xdg_toplevel state decoding, and zxdg_exporter_v2 handles.
package surface

import (
	"encoding/binary"
	"math"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"github.com/ekesti/wlx/proto/xdg"
)

// Rect is an integer surface-local rectangle in logical coordinates.
type Rect struct {
	X, Y, W, H int32
}

// SetOpaqueRegion sets surf's opaque region to (0, 0, w, h).
func SetOpaqueRegion(comp core.Compositor, surf core.Surface, w, h int32) {
	if comp.IsZero() || surf.IsZero() {
		return
	}
	reg, err := comp.CreateRegion()
	if err != nil {
		return
	}
	_ = reg.Add(0, 0, w, h)
	_ = surf.SetOpaqueRegion(reg)
	_ = reg.Destroy()
}

// ClearOpaqueRegion clears surf's opaque region (marking the surface potentially transparent).
func ClearOpaqueRegion(surf core.Surface) {
	if surf.IsZero() {
		return
	}
	_ = surf.SetOpaqueRegion(core.Region{})
}

// SetInputRegion sets surf's input region to the union of rects.
// Passing an empty (non-nil or nil) slice creates an empty wl_region, making
// the surface click-through (ignoring pointer/touch input).
func SetInputRegion(comp core.Compositor, surf core.Surface, rects []Rect) {
	if comp.IsZero() || surf.IsZero() {
		return
	}
	reg, err := comp.CreateRegion()
	if err != nil {
		return
	}
	for _, r := range rects {
		if r.W > 0 && r.H > 0 {
			_ = reg.Add(r.X, r.Y, r.W, r.H)
		}
	}
	_ = surf.SetInputRegion(reg)
	_ = reg.Destroy()
}

// ClearInputRegion resets surf's input region to the default (entire surface accepts input).
func ClearInputRegion(surf core.Surface) {
	if surf.IsZero() {
		return
	}
	_ = surf.SetInputRegion(core.Region{})
}

// ApplyViewport configures wp_viewport.set_destination when vp is non-zero,
// falling back to wl_surface.set_buffer_scale on wl_surface v3+.
func ApplyViewport(surf core.Surface, vp wp.Viewport, logicalW, logicalH int32, scale float64) {
	if surf.IsZero() {
		return
	}
	if !vp.IsZero() {
		_ = vp.SetDestination(logicalW, logicalH)
	} else if surf.Version() >= 3 {
		sc := max(int32(math.Round(scale)), 1)
		_ = surf.SetBufferScale(sc)
	}
}

// Unmap detaches any buffer from surf and commits so the compositor unmaps it.
func Unmap(surf core.Surface) {
	if surf.IsZero() {
		return
	}
	_ = surf.Attach(core.Buffer{}, 0, 0)
	_ = surf.Commit()
}

// ToplevelStates holds decoded boolean flags from xdg_toplevel.configure states.
type ToplevelStates struct {
	Maximized  bool
	Fullscreen bool
	Resizing   bool
	Activated  bool
	Tiled      bool
	Suspended  bool
}

// DecodeToplevelStates parses the raw little-endian uint32 state array from xdg_toplevel.configure.
func DecodeToplevelStates(raw []byte) ToplevelStates {
	var st ToplevelStates
	for i := 0; i+4 <= len(raw); i += 4 {
		switch binary.LittleEndian.Uint32(raw[i:]) {
		case xdg.ToplevelStateMaximized:
			st.Maximized = true
		case xdg.ToplevelStateFullscreen:
			st.Fullscreen = true
		case xdg.ToplevelStateResizing:
			st.Resizing = true
		case xdg.ToplevelStateActivated:
			st.Activated = true
		case xdg.ToplevelStateTiledLeft, xdg.ToplevelStateTiledRight, xdg.ToplevelStateTiledTop, xdg.ToplevelStateTiledBottom:
			st.Tiled = true
		case xdg.ToplevelStateSuspended:
			st.Suspended = true
		}
	}
	return st
}

// ExportToplevel exports surf via zxdg_exporter_v2 and invokes ready with the
// compositor's handle string (or "" if export is unavailable/canceled) plus an
// idempotent unexport cleanup function. The returned cancel function aborts a
// pending export before the handle event arrives (e.g. when the window closes).
func ExportToplevel(conn wlx.Transport, exporter xdg.ExporterV2, surf core.Surface, ready func(handle string, unexport func())) (cancel func()) {
	if exporter.IsZero() || surf.IsZero() {
		ready("", nil)
		return nil
	}
	exp, err := exporter.ExportToplevel(surf)
	if err != nil {
		ready("", nil)
		return nil
	}
	var done, unexported bool
	unexport := func() {
		if unexported {
			return
		}
		unexported = true
		_ = exp.Destroy()
		if conn != nil {
			_ = conn.TryFlush()
		}
	}
	exp.SetListener(xdg.ExportedV2Listener{
		Handle: func(handle string) {
			if done {
				return
			}
			done = true
			if handle == "" {
				unexport()
				ready("", nil)
				return
			}
			ready(handle, unexport)
		},
	})
	if conn != nil {
		_ = conn.Flush()
	}
	return func() {
		if done {
			return
		}
		done = true
		unexport()
		ready("", nil)
	}
}
