//go:build linux && (amd64 || arm64)

package dmabuf_test

import (
	"testing"
	"time"

	"github.com/ekesti/wlx/dmabuf"
	"golang.org/x/sys/unix"
)

func openBenchDRMNode(b *testing.B) *dmabuf.DRMNode {
	b.Helper()
	path, err := dmabuf.FindRenderNode(0)
	if err != nil {
		b.Skipf("no DRM render node: %v", err)
	}
	node, err := dmabuf.OpenRenderNode(path)
	if err != nil {
		b.Skipf("open %s: %v", path, err)
	}
	return node
}

// BenchmarkDRMSyncobjSignalWait measures pure-Go DRM_IOCTL_SYNCOBJ_TIMELINE_SIGNAL
// + non-blocking DRM_IOCTL_SYNCOBJ_TIMELINE_WAIT kernel roundtrip cost.
func BenchmarkDRMSyncobjSignalWait(b *testing.B) {
	node := openBenchDRMNode(b)
	defer node.Close()

	h, err := node.CreateSyncobj(false)
	if err != nil {
		b.Fatalf("CreateSyncobj: %v", err)
	}
	defer node.DestroySyncobj(h)

	handles := []dmabuf.SyncobjHandle{h}
	points := []uint64{0}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		points[0] = uint64(i + 1)
		if err := node.TimelineSignal(handles, points); err != nil {
			b.Fatalf("TimelineSignal: %v", err)
		}
		if _, err := node.TimelineWait(handles, points, 0, dmabuf.SyncobjWaitAll); err != nil {
			b.Fatalf("TimelineWait: %v", err)
		}
	}
	b.StopTimer()
}

// BenchmarkDRMSyncobjTransferExport measures the per-frame explicit-sync
// release path: timeline->binary Transfer + ExportSyncFile + close.
func BenchmarkDRMSyncobjTransferExport(b *testing.B) {
	node := openBenchDRMNode(b)
	defer node.Close()

	tl, err := node.CreateSyncobj(false)
	if err != nil {
		b.Fatalf("CreateSyncobj(tl): %v", err)
	}
	defer node.DestroySyncobj(tl)

	scratch, err := node.CreateSyncobj(false)
	if err != nil {
		b.Fatalf("CreateSyncobj(scratch): %v", err)
	}
	defer node.DestroySyncobj(scratch)

	if err := node.TimelineSignal([]dmabuf.SyncobjHandle{tl}, []uint64{1}); err != nil {
		b.Fatalf("TimelineSignal: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := node.Transfer(scratch, 0, tl, 1); err != nil {
			b.Fatalf("Transfer: %v", err)
		}
		fd, err := node.ExportSyncFile(scratch)
		if err != nil {
			b.Fatalf("ExportSyncFile: %v", err)
		}
		_ = unix.Close(fd)
	}
	b.StopTimer()
}

func BenchmarkMonotonicDeadline(b *testing.B) {
	b.ReportAllocs()
	var sink int64
	for i := 0; i < b.N; i++ {
		sink += dmabuf.MonotonicDeadline(16 * time.Millisecond)
	}
	_ = sink
}
