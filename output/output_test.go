//go:build linux

package output_test

import (
	"testing"

	"github.com/ekesti/wlx/output"
)

func TestOutputInfoGeometryScaleRotationAndInternal(t *testing.T) {
	info := &output.Info{
		NameID:     1,
		Connector:  "eDP-1",
		Label:      "Built-in",
		Width:      1920,
		Height:     1080,
		Transform:  1, // 90 deg CCW -> 270 deg CW; physical 1080x1920
		LogicalX:   0,
		LogicalY:   0,
		LogicalW:   720,
		LogicalH:   1280,
		HasLogical: true,
		Scale:      2,
	}
	if rot := info.RotationDegrees(); rot != 270 {
		t.Fatalf("RotationDegrees(transform_90) = %d, want 270", rot)
	}
	if rot := (&output.Info{Transform: 3}).RotationDegrees(); rot != 90 {
		t.Fatalf("RotationDegrees(transform_270) = %d, want 90", rot)
	}
	if !info.IsInternal() {
		t.Fatal("eDP-1 should be internal")
	}
	if sf := info.ScaleFactor(); sf != 1.5 {
		t.Fatalf("ScaleFactor = %v, want 1.5", sf)
	}
	x, y, w, h := info.LogicalBounds()
	if x != 0 || y != 0 || w != 720 || h != 1280 {
		t.Fatalf("LogicalBounds = (%d,%d,%d,%d), want (0,0,720,1280)", x, y, w, h)
	}

	// Fallback without zxdg_output_v1 uses physical dimensions / integer scale.
	fallback := &output.Info{
		Connector: "DP-2",
		X:         1646,
		Y:         0,
		Width:     3840,
		Height:    2160,
		Scale:     2,
	}
	if fallback.IsInternal() {
		t.Fatal("DP-2 should not be internal")
	}
	x, y, w, h = fallback.LogicalBounds()
	if x != 1646 || y != 0 || w != 1920 || h != 1080 {
		t.Fatalf("fallback LogicalBounds = (%d,%d,%d,%d), want (1646,0,1920,1080)", x, y, w, h)
	}
	if sf := fallback.ScaleFactor(); sf != 2 {
		t.Fatalf("fallback ScaleFactor = %v, want 2", sf)
	}
}
