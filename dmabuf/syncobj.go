//go:build linux && (amd64 || arm64)

package dmabuf

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/wp"
	"golang.org/x/sys/unix"
)

// Generic Linux ioctl encoding for amd64 and arm64.
const (
	iocWrite = 1
	iocRead  = 2
	iocRW    = iocRead | iocWrite
)

func ioc(dir, typ, nr, size uintptr) uintptr {
	return (dir << 30) | (size << 16) | (typ << 8) | nr
}

// DRM syncobj UAPI constants (verified against linux/drm.h).
const (
	drmIOCTLBase = 'd'

	SyncobjCreateSignaled = 1 << 0

	syncobjFDToHandleImportSyncFile = 1 << 0
	syncobjHandleToFDExportSyncFile = 1 << 0

	// Wait flags for TimelineWait and RegisterEventFD.
	SyncobjWaitAll       uint32 = 1 << 0
	SyncobjWaitForSubmit uint32 = 1 << 1
	SyncobjWaitAvailable uint32 = 1 << 2
	SyncobjWaitDeadline  uint32 = 1 << 3

	syncobjQueryLastSubmitted uint32 = 1 << 0
)

// DMA-BUF UAPI constants (verified against linux/dma-buf.h).
const (
	dmaBufIOCTLBase = 'b'

	// Flags for ExportSyncFile, ImportSyncFile, and SyncCPU.
	SyncRead  uint32 = 1 << 0
	SyncWrite uint32 = 2 << 0
	SyncRW    uint32 = SyncRead | SyncWrite
	SyncStart uint32 = 0 << 2
	SyncEnd   uint32 = 1 << 2
)

type drmSyncobjCreate struct {
	handle uint32
	flags  uint32
}

type drmSyncobjDestroy struct {
	handle uint32
	pad    uint32
}

type drmSyncobjHandle struct {
	handle uint32
	flags  uint32
	fd     int32
	pad    uint32
	point  uint64
}

type drmSyncobjTransfer struct {
	srcHandle uint32
	dstHandle uint32
	srcPoint  uint64
	dstPoint  uint64
	flags     uint32
	pad       uint32
}

type drmSyncobjTimelineWait struct {
	handles       uint64
	points        uint64
	timeoutNsec   int64
	countHandles  uint32
	flags         uint32
	firstSignaled uint32
	pad           uint32
	deadlineNsec  uint64
}

type drmSyncobjTimelineArray struct {
	handles      uint64
	points       uint64
	countHandles uint32
	flags        uint32
}

type drmSyncobjEventFD struct {
	handle uint32
	flags  uint32
	point  uint64
	fd     int32
	pad    uint32
}

type dmaBufSync struct {
	flags uint64
}

type dmaBufSyncFile struct {
	flags uint32
	fd    int32
}

// Linux sync_file UAPI (linux/sync_file.h).
type syncMergeData struct {
	name  [32]byte
	fd2   int32
	fence int32
	flags uint32
	pad   uint32
}

const syncIOCMagic = '>'

var (
	ioctlSyncobjCreate         = ioc(iocRW, drmIOCTLBase, 0xBF, unsafe.Sizeof(drmSyncobjCreate{}))
	ioctlSyncobjDestroy        = ioc(iocRW, drmIOCTLBase, 0xC0, unsafe.Sizeof(drmSyncobjDestroy{}))
	ioctlSyncobjHandleToFD     = ioc(iocRW, drmIOCTLBase, 0xC1, unsafe.Sizeof(drmSyncobjHandle{}))
	ioctlSyncobjFDToHandle     = ioc(iocRW, drmIOCTLBase, 0xC2, unsafe.Sizeof(drmSyncobjHandle{}))
	ioctlSyncobjTimelineWait   = ioc(iocRW, drmIOCTLBase, 0xCA, unsafe.Sizeof(drmSyncobjTimelineWait{}))
	ioctlSyncobjQuery          = ioc(iocRW, drmIOCTLBase, 0xCB, unsafe.Sizeof(drmSyncobjTimelineArray{}))
	ioctlSyncobjTransfer       = ioc(iocRW, drmIOCTLBase, 0xCC, unsafe.Sizeof(drmSyncobjTransfer{}))
	ioctlSyncobjTimelineSignal = ioc(iocRW, drmIOCTLBase, 0xCD, unsafe.Sizeof(drmSyncobjTimelineArray{}))
	ioctlSyncobjEventFD        = ioc(iocRW, drmIOCTLBase, 0xCF, unsafe.Sizeof(drmSyncobjEventFD{}))

	ioctlDMABufSync           = ioc(iocWrite, dmaBufIOCTLBase, 0, unsafe.Sizeof(dmaBufSync{}))
	ioctlDMABufExportSyncFile = ioc(iocRW, dmaBufIOCTLBase, 2, unsafe.Sizeof(dmaBufSyncFile{}))
	ioctlDMABufImportSyncFile = ioc(iocWrite, dmaBufIOCTLBase, 3, unsafe.Sizeof(dmaBufSyncFile{}))

	ioctlSyncMerge = ioc(iocRW, syncIOCMagic, 3, unsafe.Sizeof(syncMergeData{}))
)

func doIoctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		if errno == 0 {
			return nil
		}
		if errno == unix.EINTR {
			continue
		}
		return errno
	}
}

// SyncobjHandle is a kernel DRM syncobj handle scoped to a DRMNode.
type SyncobjHandle uint32

// DRMNode wraps an open /dev/dri/renderD* file descriptor for pure-Go DRM
// syncobj timeline operations (zero libdrm C dependency).
type DRMNode struct {
	mu   sync.RWMutex
	fd   int
	path string
}

// OpenRenderNode opens a DRM render node (e.g. "/dev/dri/renderD128").
func OpenRenderNode(path string) (*DRMNode, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("wlx/dmabuf: open %s: %w", path, err)
	}
	return &DRMNode{fd: fd, path: path}, nil
}

// OpenRenderNodeForDevice locates and opens the DRM render node matching dev.
func OpenRenderNodeForDevice(dev DevID) (*DRMNode, error) {
	path, err := FindRenderNode(dev)
	if err != nil {
		return nil, err
	}
	return OpenRenderNode(path)
}

// FD returns the borrowed render node file descriptor (or -1 if closed).
func (n *DRMNode) FD() int {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.fd
}

func (n *DRMNode) Path() string { return n.path }

func (n *DRMNode) Close() error {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	fd := n.fd
	n.fd = -1
	n.mu.Unlock()
	if fd < 0 {
		return nil
	}
	return unix.Close(fd)
}

func (n *DRMNode) ioctl(req uintptr, arg unsafe.Pointer) error {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.fd < 0 {
		return wlx.ErrDestroyed
	}
	return doIoctl(n.fd, req, arg)
}

// CreateSyncobj allocates a new DRM syncobj handle on this render node.
func (n *DRMNode) CreateSyncobj(signaled bool) (SyncobjHandle, error) {
	var arg drmSyncobjCreate
	if signaled {
		arg.flags = SyncobjCreateSignaled
	}
	if err := n.ioctl(ioctlSyncobjCreate, unsafe.Pointer(&arg)); err != nil {
		return 0, fmt.Errorf("wlx/dmabuf: DRM_IOCTL_SYNCOBJ_CREATE: %w", err)
	}
	return SyncobjHandle(arg.handle), nil
}

// DestroySyncobj destroys a DRM syncobj handle.
func (n *DRMNode) DestroySyncobj(h SyncobjHandle) error {
	if h == 0 {
		return nil
	}
	arg := drmSyncobjDestroy{handle: uint32(h)}
	return n.ioctl(ioctlSyncobjDestroy, unsafe.Pointer(&arg))
}

// ExportSyncobjFD exports h as a raw DRM syncobj FD suitable for
// wp_linux_drm_syncobj_manager_v1.import_timeline.
func (n *DRMNode) ExportSyncobjFD(h SyncobjHandle) (int, error) {
	arg := drmSyncobjHandle{handle: uint32(h)}
	if err := n.ioctl(ioctlSyncobjHandleToFD, unsafe.Pointer(&arg)); err != nil {
		return -1, fmt.Errorf("wlx/dmabuf: DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD: %w", err)
	}
	return int(arg.fd), nil
}

// ImportSyncobjFD imports a raw DRM syncobj FD as a handle on this render node.
func (n *DRMNode) ImportSyncobjFD(fd int) (SyncobjHandle, error) {
	arg := drmSyncobjHandle{fd: int32(fd)}
	if err := n.ioctl(ioctlSyncobjFDToHandle, unsafe.Pointer(&arg)); err != nil {
		return 0, fmt.Errorf("wlx/dmabuf: DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE: %w", err)
	}
	return SyncobjHandle(arg.handle), nil
}

// ImportSyncFile imports a Linux sync_file FD (e.g., from Vulkan
// vkGetSemaphoreFdKHR(SYNC_FD)) into binary syncobj handle h.
func (n *DRMNode) ImportSyncFile(h SyncobjHandle, syncFileFD int) error {
	arg := drmSyncobjHandle{
		handle: uint32(h),
		flags:  syncobjFDToHandleImportSyncFile,
		fd:     int32(syncFileFD),
	}
	if err := n.ioctl(ioctlSyncobjFDToHandle, unsafe.Pointer(&arg)); err != nil {
		return fmt.Errorf("wlx/dmabuf: DRM_IOCTL_SYNCOBJ_FD_TO_HANDLE(IMPORT_SYNC_FILE): %w", err)
	}
	return nil
}

// ExportSyncFile exports the fence currently held in binary syncobj handle h
// as a Linux sync_file FD (ready for Vulkan vkImportSemaphoreFdKHR(SYNC_FD)).
func (n *DRMNode) ExportSyncFile(h SyncobjHandle) (int, error) {
	arg := drmSyncobjHandle{
		handle: uint32(h),
		flags:  syncobjHandleToFDExportSyncFile,
	}
	if err := n.ioctl(ioctlSyncobjHandleToFD, unsafe.Pointer(&arg)); err != nil {
		return -1, fmt.Errorf("wlx/dmabuf: DRM_IOCTL_SYNCOBJ_HANDLE_TO_FD(EXPORT_SYNC_FILE): %w", err)
	}
	return int(arg.fd), nil
}

// Transfer copies a fence between timeline/binary syncobj points
// (point == 0 denotes binary syncobj semantics).
func (n *DRMNode) Transfer(dst SyncobjHandle, dstPoint uint64, src SyncobjHandle, srcPoint uint64) error {
	arg := drmSyncobjTransfer{
		srcHandle: uint32(src),
		dstHandle: uint32(dst),
		srcPoint:  srcPoint,
		dstPoint:  dstPoint,
	}
	if err := n.ioctl(ioctlSyncobjTransfer, unsafe.Pointer(&arg)); err != nil {
		return fmt.Errorf("wlx/dmabuf: DRM_IOCTL_SYNCOBJ_TRANSFER: %w", err)
	}
	return nil
}

// TimelineWait waits on one or more timeline syncobj points until timeoutNsec
// (absolute CLOCK_MONOTONIC nanoseconds; 0 polls immediately).
//
// Kernel semantics: waiting on a timeline point with no fence submitted yet
// returns EINVAL unless SyncobjWaitForSubmit (wait for submit + signal) or
// SyncobjWaitAvailable (wait for fence materialization without GPU stall) is set.
func (n *DRMNode) TimelineWait(handles []SyncobjHandle, points []uint64, timeoutNsec int64, flags uint32) (uint32, error) {
	if len(handles) == 0 || len(handles) != len(points) {
		return 0, fmt.Errorf("wlx/dmabuf: TimelineWait mismatched slice lengths")
	}
	var pin runtime.Pinner
	pin.Pin(&handles[0])
	pin.Pin(&points[0])
	defer pin.Unpin()

	arg := drmSyncobjTimelineWait{
		handles:      uint64(uintptr(unsafe.Pointer(&handles[0]))),
		points:       uint64(uintptr(unsafe.Pointer(&points[0]))),
		timeoutNsec:  timeoutNsec,
		countHandles: uint32(len(handles)),
		flags:        flags,
	}
	if err := n.ioctl(ioctlSyncobjTimelineWait, unsafe.Pointer(&arg)); err != nil {
		return 0, err
	}
	return arg.firstSignaled, nil
}

// TimelineSignal signals the specified timeline points from the CPU.
func (n *DRMNode) TimelineSignal(handles []SyncobjHandle, points []uint64) error {
	if len(handles) == 0 || len(handles) != len(points) {
		return fmt.Errorf("wlx/dmabuf: TimelineSignal mismatched slice lengths")
	}
	var pin runtime.Pinner
	pin.Pin(&handles[0])
	pin.Pin(&points[0])
	defer pin.Unpin()

	arg := drmSyncobjTimelineArray{
		handles:      uint64(uintptr(unsafe.Pointer(&handles[0]))),
		points:       uint64(uintptr(unsafe.Pointer(&points[0]))),
		countHandles: uint32(len(handles)),
	}
	return n.ioctl(ioctlSyncobjTimelineSignal, unsafe.Pointer(&arg))
}

// TimelineQuery queries the highest signaled (or last submitted if lastSubmitted)
// timeline point for each syncobj handle.
func (n *DRMNode) TimelineQuery(handles []SyncobjHandle, lastSubmitted bool) ([]uint64, error) {
	if len(handles) == 0 {
		return nil, nil
	}
	points := make([]uint64, len(handles))
	var pin runtime.Pinner
	pin.Pin(&handles[0])
	pin.Pin(&points[0])
	defer pin.Unpin()

	var flags uint32
	if lastSubmitted {
		flags = syncobjQueryLastSubmitted
	}
	arg := drmSyncobjTimelineArray{
		handles:      uint64(uintptr(unsafe.Pointer(&handles[0]))),
		points:       uint64(uintptr(unsafe.Pointer(&points[0]))),
		countHandles: uint32(len(handles)),
		flags:        flags,
	}
	if err := n.ioctl(ioctlSyncobjQuery, unsafe.Pointer(&arg)); err != nil {
		return nil, fmt.Errorf("wlx/dmabuf: DRM_IOCTL_SYNCOBJ_QUERY: %w", err)
	}
	return points, nil
}

// RegisterEventFD wires a Linux eventfd to fire when (h, point) becomes
// signaled (or materialized if waitAvailable is true), enabling non-blocking
// epoll integration for release points.
func (n *DRMNode) RegisterEventFD(h SyncobjHandle, point uint64, eventFD int, waitAvailable bool) error {
	var flags uint32
	if waitAvailable {
		flags = SyncobjWaitAvailable
	}
	arg := drmSyncobjEventFD{
		handle: uint32(h),
		flags:  flags,
		point:  point,
		fd:     int32(eventFD),
	}
	if err := n.ioctl(ioctlSyncobjEventFD, unsafe.Pointer(&arg)); err != nil {
		return fmt.Errorf("wlx/dmabuf: DRM_IOCTL_SYNCOBJ_EVENTFD: %w", err)
	}
	return nil
}

// MonotonicDeadline converts a relative timeout duration to an absolute
// CLOCK_MONOTONIC nanosecond timestamp suitable for DRMNode.TimelineWait:
//   - d == 0 returns 0 (non-blocking poll)
//   - d < 0 returns math.MaxInt64 (wait indefinitely)
//   - d > 0 returns CLOCK_MONOTONIC now + d
func MonotonicDeadline(d time.Duration) int64 {
	if d == 0 {
		return 0
	}
	if d < 0 {
		return math.MaxInt64
	}
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return math.MaxInt64
	}
	now := ts.Nano()
	if now > math.MaxInt64-int64(d) {
		return math.MaxInt64
	}
	return now + int64(d)
}

// Timeline pairs a kernel DRM syncobj timeline with its imported Wayland
// wp_linux_drm_syncobj_timeline_v1 object and a reusable scratch binary syncobj
// for portable SYNC_FD <-> timeline bridging across Mesa and NVIDIA.
type Timeline struct {
	mu      sync.Mutex
	node    *DRMNode
	handle  SyncobjHandle
	scratch SyncobjHandle
	WL      wp.LinuxDrmSyncobjTimelineV1
	seq     atomic.Uint64
}

// NewTimeline creates a DRM syncobj timeline and imports it into Wayland via mgr.
// Remember to use a dedicated release Timeline per buffer (not one shared across
// buffers) because compositors may release frames out of order.
func NewTimeline(node *DRMNode, mgr wp.LinuxDrmSyncobjManagerV1) (*Timeline, error) {
	h, err := node.CreateSyncobj(false)
	if err != nil {
		return nil, err
	}
	scratch, err := node.CreateSyncobj(false)
	if err != nil {
		_ = node.DestroySyncobj(h)
		return nil, err
	}
	fd, err := node.ExportSyncobjFD(h)
	if err != nil {
		_ = node.DestroySyncobj(scratch)
		_ = node.DestroySyncobj(h)
		return nil, err
	}
	wlTL, err := mgr.ImportTimeline(fd)
	_ = unix.Close(fd)
	if err != nil {
		_ = node.DestroySyncobj(scratch)
		_ = node.DestroySyncobj(h)
		return nil, fmt.Errorf("wlx/dmabuf: import_timeline: %w", err)
	}
	return &Timeline{
		node:    node,
		handle:  h,
		scratch: scratch,
		WL:      wlTL,
	}, nil
}

// NextPoint allocates the next monotonically increasing timeline point (>= 1).
func (t *Timeline) NextPoint() uint64 {
	return t.seq.Add(1)
}

// Handle returns the underlying kernel SyncobjHandle.
func (t *Timeline) Handle() SyncobjHandle {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.handle
}

// AttachSyncFile imports a Vulkan-exported SYNC_FD into a newly allocated
// timeline point on t, ready to pass to SetAcquirePoint.
func (t *Timeline) AttachSyncFile(syncFileFD int) (uint64, error) {
	if t == nil {
		return 0, wlx.ErrDestroyed
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.handle == 0 || t.node == nil {
		return 0, wlx.ErrDestroyed
	}
	if err := t.node.ImportSyncFile(t.scratch, syncFileFD); err != nil {
		return 0, err
	}
	pt := t.NextPoint()
	if err := t.node.Transfer(t.handle, pt, t.scratch, 0); err != nil {
		return 0, err
	}
	return pt, nil
}

// ExportPointSyncFile waits up to timeout until a fence is materialized at point
// (using SyncobjWaitAvailable so it does not stall for GPU execution), then
// exports a Linux sync_file FD ready for Vulkan vkImportSemaphoreFdKHR or
// SYNC_IOC_MERGE. Pass timeout == 0 to poll immediately or < 0 to wait
// indefinitely.
func (t *Timeline) ExportPointSyncFile(point uint64, timeout time.Duration) (int, error) {
	if t == nil {
		return -1, wlx.ErrDestroyed
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.handle == 0 || t.node == nil {
		return -1, wlx.ErrDestroyed
	}
	hs := []SyncobjHandle{t.handle}
	pts := []uint64{point}
	if _, err := t.node.TimelineWait(hs, pts, MonotonicDeadline(timeout), SyncobjWaitAvailable); err != nil {
		return -1, err
	}
	if err := t.node.Transfer(t.scratch, 0, t.handle, point); err != nil {
		return -1, err
	}
	return t.node.ExportSyncFile(t.scratch)
}

// ExportReleaseSyncFile waits up to timeout until the compositor has
// materialized a fence at point (using SyncobjWaitAvailable so it does not
// stall for GPU execution), then exports a Linux sync_file FD ready for Vulkan
// vkImportSemaphoreFdKHR. Pass timeout == 0 to poll immediately or < 0 to wait
// indefinitely.
func (t *Timeline) ExportReleaseSyncFile(point uint64, timeout time.Duration) (int, error) {
	return t.ExportPointSyncFile(point, timeout)
}

// SetAcquirePoint sets (t, point) as the acquire point on syncSurf.
func (t *Timeline) SetAcquirePoint(syncSurf wp.LinuxDrmSyncobjSurfaceV1, point uint64) error {
	return syncSurf.SetAcquirePoint(t.WL, uint32(point>>32), uint32(point))
}

// SetReleasePoint sets (t, point) as the release point on syncSurf.
func (t *Timeline) SetReleasePoint(syncSurf wp.LinuxDrmSyncobjSurfaceV1, point uint64) error {
	return syncSurf.SetReleasePoint(t.WL, uint32(point>>32), uint32(point))
}

// Close destroys the Wayland timeline object and kernel syncobj handles.
func (t *Timeline) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.WL.IsZero() {
		_ = t.WL.Destroy()
		t.WL = wp.LinuxDrmSyncobjTimelineV1{}
	}
	if t.node != nil {
		_ = t.node.DestroySyncobj(t.scratch)
		_ = t.node.DestroySyncobj(t.handle)
		t.scratch = 0
		t.handle = 0
	}
	return nil
}

// ExportDMABufSyncFile exports the current implicit synchronization fences on a
// dma-buf FD as a Linux sync_file FD (requires Linux 5.20+).
// Pass SyncRead to wait on writers, or SyncWrite to wait on all readers/writers.
// Useful when presenting DMA-BUFs on compositors without wp_linux_drm_syncobj_v1.
func ExportDMABufSyncFile(dmabufFD int, flags uint32) (int, error) {
	arg := dmaBufSyncFile{flags: flags, fd: -1}
	if err := doIoctl(dmabufFD, ioctlDMABufExportSyncFile, unsafe.Pointer(&arg)); err != nil {
		return -1, fmt.Errorf("wlx/dmabuf: DMA_BUF_IOCTL_EXPORT_SYNC_FILE: %w", err)
	}
	return int(arg.fd), nil
}

// ImportDMABufSyncFile inserts a Linux sync_file FD (e.g., from Vulkan
// vkGetSemaphoreFdKHR(SYNC_FD)) into a dma-buf FD's implicit sync reservation
// (requires Linux 5.20+). Pass SyncWrite after GPU rendering so the compositor
// waits on the fence before scanning out or texturing the buffer.
func ImportDMABufSyncFile(dmabufFD int, syncFileFD int, flags uint32) error {
	arg := dmaBufSyncFile{flags: flags, fd: int32(syncFileFD)}
	if err := doIoctl(dmabufFD, ioctlDMABufImportSyncFile, unsafe.Pointer(&arg)); err != nil {
		return fmt.Errorf("wlx/dmabuf: DMA_BUF_IOCTL_IMPORT_SYNC_FILE: %w", err)
	}
	return nil
}

// SyncDMABufCPU brackets CPU mmap reads/writes on a dma-buf FD
// (e.g. SyncStart|SyncRead before reading, SyncEnd|SyncRead after).
func SyncDMABufCPU(dmabufFD int, flags uint32) error {
	arg := dmaBufSync{flags: uint64(flags)}
	return doIoctl(dmabufFD, ioctlDMABufSync, unsafe.Pointer(&arg))
}

// MergeSyncFiles merges two Linux sync_file FDs into a new sync_file FD that
// signals once both input fences have signaled (SYNC_IOC_MERGE).
func MergeSyncFiles(fd1, fd2 int) (int, error) {
	arg := syncMergeData{fd2: int32(fd2), fence: -1}
	copy(arg.name[:], "wlx-merge")
	if err := doIoctl(fd1, ioctlSyncMerge, unsafe.Pointer(&arg)); err != nil {
		return -1, fmt.Errorf("wlx/dmabuf: SYNC_IOC_MERGE: %w", err)
	}
	return int(arg.fence), nil
}

// IsTimeout reports whether err is ETIME/ETIMEDOUT from TimelineWait.
func IsTimeout(err error) bool {
	return errors.Is(err, unix.ETIME) || errors.Is(err, unix.ETIMEDOUT)
}
