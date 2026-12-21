//go:build linux && (amd64 || arm64)

package dmabuf

import (
	"errors"
	"testing"
	"unsafe"

	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wp"
	"ekesti.dev/wlx/wire"
	"golang.org/x/sys/unix"
)

type syncFileInfoTest struct {
	name          [32]byte
	status        int32
	flags         uint32
	numFences     uint32
	pad           uint32
	syncFenceInfo uint64
}

func testSyncFileName(t *testing.T, fd int) string {
	t.Helper()
	req := ioc(iocRW, syncIOCMagic, 4, unsafe.Sizeof(syncFileInfoTest{}))
	var info syncFileInfoTest
	if err := doIoctl(fd, req, unsafe.Pointer(&info)); err != nil {
		t.Fatalf("SYNC_IOC_FILE_INFO: %v", err)
	}
	n := 0
	for n < len(info.name) && info.name[n] != 0 {
		n++
	}
	return string(info.name[:n])
}

func TestExplicitSyncPreservesProducerAcquireDependency(t *testing.T) {
	path, err := FindRenderNode(0)
	if err != nil {
		t.Skipf("no DRM render node: %v", err)
	}
	node, err := OpenRenderNode(path)
	if err != nil {
		t.Skipf("open %s: %v", path, err)
	}
	defer node.Close()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])
	conn, err := wire.ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	reg, _ := core.DisplayFromObject(conn.Display()).GetRegistry()
	compObj, _ := reg.Bind(1, &core.CompositorInterface, 4)
	dmObj, _ := reg.Bind(2, &wp.LinuxDmabufV1Interface, 4)
	syncObj, _ := reg.Bind(3, &wp.LinuxDrmSyncobjManagerV1Interface, 1)

	surf, err := core.CompositorFromObject(compObj).CreateSurface()
	if err != nil {
		t.Fatalf("CreateSurface: %v", err)
	}
	dm := wp.LinuxDmabufV1FromObject(dmObj)
	syncMgr := wp.LinuxDrmSyncobjManagerV1FromObject(syncObj)

	dmSurf, err := NewSurface(surf, dm, syncMgr, node)
	if err != nil {
		t.Fatalf("NewSurface: %v", err)
	}
	defer dmSurf.Close()

	planeFD, err := unix.MemfdCreate("explicit-slot", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("MemfdCreate: %v", err)
	}
	defer unix.Close(planeFD)
	_ = unix.Ftruncate(planeFD, 4096)

	sl, err := dmSurf.RegisterSlotImmed(BufferDesc{
		Width:    32,
		Height:   32,
		Format:   FormatARGB8888,
		Modifier: ModifierLinear,
		Planes:   []Plane{{FD: planeFD, Stride: 32 * 4}},
	})
	if err != nil {
		t.Fatalf("RegisterSlotImmed: %v", err)
	}
	defer dmSurf.DestroySlot(sl)

	// First acquire: no prior release or acquire dependency -> fd=-1, ready=true.
	fd, ready, err := dmSurf.AcquireWaitSyncFile(sl, 0)
	if err != nil || !ready || fd >= 0 {
		t.Fatalf("first AcquireWaitSyncFile = (fd=%d, ready=%v, err=%v), want (-1, true, nil)", fd, ready, err)
	}

	// Present Frame 1 using an exported sync_file so AttachSyncFile runs.
	binObj, err := node.CreateSyncobj(true)
	if err != nil {
		t.Fatalf("CreateSyncobj: %v", err)
	}
	defer node.DestroySyncobj(binObj)
	acqSF, err := node.ExportSyncFile(binObj)
	if err != nil {
		t.Fatalf("ExportSyncFile: %v", err)
	}
	defer unix.Close(acqSF)

	if err := dmSurf.Present(sl, 32, 32, acqSF); err != nil {
		t.Fatalf("Present frame 1: %v", err)
	}

	// Re-presenting an already-submitted explicit slot must fail with ErrSlotBusy
	// before advancing timelines.
	relBefore := sl.pendingReleasePoint
	acqBefore := sl.pendingAcquirePoint
	if relBefore == 0 || acqBefore == 0 {
		t.Fatalf("expected non-zero pending points after Present, got rel=%d acq=%d", relBefore, acqBefore)
	}
	if err := dmSurf.Present(sl, 32, 32, -1); !errors.Is(err, ErrSlotBusy) {
		t.Fatalf("re-Present submitted explicit slot = %v, want ErrSlotBusy", err)
	}
	if sl.pendingReleasePoint != relBefore || sl.pendingAcquirePoint != acqBefore {
		t.Fatalf("rejected Present mutated timeline points")
	}

	// Before compositor signals releaseTL, AcquireWaitSyncFile must report not ready.
	if fd, ready, err := dmSurf.AcquireWaitSyncFile(sl, 0); err != nil || ready || fd >= 0 {
		t.Fatalf("AcquireWaitSyncFile before release = (fd=%d, ready=%v, err=%v), want (-1, false, nil)", fd, ready, err)
	}

	// Simulate early compositor release (frame skipped/discarded) while the
	// previous producer acquire point is still unmaterialized/pending.
	unreadyAcqPt := dmSurf.acquireTL.NextPoint()
	sl.mu.Lock()
	sl.pendingAcquirePoint = unreadyAcqPt
	sl.mu.Unlock()

	if err := node.TimelineSignal([]SyncobjHandle{sl.releaseTL.Handle()}, []uint64{relBefore}); err != nil {
		t.Fatalf("TimelineSignal releaseTL: %v", err)
	}
	if fd, ready, err := dmSurf.AcquireWaitSyncFile(sl, 0); err != nil || ready || fd >= 0 {
		t.Fatalf("AcquireWaitSyncFile with signaled release but pending producer acquire = (fd=%d, ready=%v, err=%v), want (-1, false, nil)", fd, ready, err)
	}

	// Once the previous producer acquire point becomes available, AcquireWaitSyncFile
	// must export BOTH release and acquire sync_files and merge them via SYNC_IOC_MERGE.
	if err := node.TimelineSignal([]SyncobjHandle{dmSurf.acquireTL.Handle()}, []uint64{unreadyAcqPt}); err != nil {
		t.Fatalf("TimelineSignal acquireTL: %v", err)
	}
	mergedFD, ready, err := dmSurf.AcquireWaitSyncFile(sl, 0)
	if err != nil || !ready || mergedFD < 0 {
		t.Fatalf("AcquireWaitSyncFile after both ready = (fd=%d, ready=%v, err=%v), want (fd>=0, true, nil)", mergedFD, ready, err)
	}
	if name := testSyncFileName(t, mergedFD); name != "wlx-merge" {
		_ = unix.Close(mergedFD)
		t.Fatalf("expected SYNC_IOC_MERGE fence named %q, got %q", "wlx-merge", name)
	}
	_ = unix.Close(mergedFD)

	// CancelAcquire must preserve BOTH pendingReleasePoint and pendingAcquirePoint
	// so the next AcquireWaitSyncFile still returns a merged sync_file.
	dmSurf.CancelAcquire(sl)
	mergedFD2, ready, err := dmSurf.AcquireWaitSyncFile(sl, 0)
	if err != nil || !ready || mergedFD2 < 0 {
		t.Fatalf("AcquireWaitSyncFile after CancelAcquire = (fd=%d, ready=%v, err=%v), want (fd>=0, true, nil)", mergedFD2, ready, err)
	}
	if name := testSyncFileName(t, mergedFD2); name != "wlx-merge" {
		_ = unix.Close(mergedFD2)
		t.Fatalf("expected SYNC_IOC_MERGE fence after cancel named %q, got %q", "wlx-merge", name)
	}
	_ = unix.Close(mergedFD2)

	// Subsequent Present advances both points cleanly.
	if err := dmSurf.Present(sl, 32, 32, -1); err != nil {
		t.Fatalf("Present frame 2: %v", err)
	}
	if sl.pendingReleasePoint <= relBefore || sl.pendingAcquirePoint <= unreadyAcqPt {
		t.Fatalf("frame 2 did not advance points: rel=%d (was %d), acq=%d (was %d)",
			sl.pendingReleasePoint, relBefore, sl.pendingAcquirePoint, unreadyAcqPt)
	}
}
