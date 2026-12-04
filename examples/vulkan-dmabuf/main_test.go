//go:build linux && (amd64 || arm64)

package main

import (
	"os"
	"testing"
)

func TestHeadlessVulkanDMABufOnPureWire(t *testing.T) {
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("WAYLAND_SOCKET") == "" {
		t.Skip("no live Wayland display available")
	}
	stats, err := runDemo(5)
	if err != nil {
		t.Fatalf("runDemo failed: %v", err)
	}
	if stats.framesPresented != 5 {
		t.Fatalf("presented %d frames, want 5", stats.framesPresented)
	}
	t.Logf("ZERO-LIBWAYLAND GPU PRESENT PASSED: %d frames, explicitSync=%v, node=%s, modifier=%#x, planes=%d",
		stats.framesPresented, stats.explicitSync, stats.renderNode, stats.modifier, stats.planes)
}
