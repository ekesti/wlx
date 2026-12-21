//go:build linux && (amd64 || arm64)

package dmabuf

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wp"
	"golang.org/x/sys/unix"
)

var (
	// ErrSlotOwnership is returned when a Slot is nil, belongs to a different
	// Surface, or does not match the Surface's synchronization mode.
	ErrSlotOwnership = errors.New("wlx/dmabuf: slot does not belong to this surface")
	// ErrSlotBusy is returned by Present when a Slot is already submitted or
	// still owned by the compositor.
	ErrSlotBusy = errors.New("wlx/dmabuf: slot is already submitted or busy")
	// ErrSlotNotAcquired is returned by Present when a Slot has not been
	// reserved via AcquireWaitSyncFile.
	ErrSlotNotAcquired = errors.New("wlx/dmabuf: slot is not acquired")
)

// Slot represents a single GPU-allocated DMA-BUF registered on a Surface.
type Slot struct {
	WL core.Buffer

	mu                  sync.Mutex
	owner               *Surface
	explicit            bool
	dmabufFDs           []int // distinct backing DMA-BUF FDs (implicit sync)
	releaseTL           *Timeline
	pendingReleasePoint uint64
	pendingAcquirePoint uint64
	acquired            bool
	submitted           bool
	busy                bool
	destroyed           bool
}

// Busy reports whether the compositor still owns this slot under implicit sync.
func (sl *Slot) Busy() bool {
	if sl == nil {
		return false
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	return sl.busy
}

// Surface coordinates DMA-BUF presentation on a wl_surface using either
// wp_linux_drm_syncobj_v1 explicit sync (when syncMgr and node are provided)
// or DMA_BUF_IOCTL_*_SYNC_FILE + wl_buffer.release implicit sync fallback.
type Surface struct {
	mu        sync.Mutex
	closed    bool
	surf      core.Surface
	dm        wp.LinuxDmabufV1
	syncMgr   wp.LinuxDrmSyncobjManagerV1
	node      *DRMNode
	syncSurf  wp.LinuxDrmSyncobjSurfaceV1
	acquireTL *Timeline
	explicit  bool
}

// NewSurface creates a DMA-BUF presenter attached to surf.
// Pass zero syncMgr or nil node to use implicit DMA-BUF sync_file bridging.
func NewSurface(surf core.Surface, dm wp.LinuxDmabufV1, syncMgr wp.LinuxDrmSyncobjManagerV1, node *DRMNode) (*Surface, error) {
	s := &Surface{
		surf:    surf,
		dm:      dm,
		syncMgr: syncMgr,
		node:    node,
	}
	if !syncMgr.IsZero() && node != nil {
		ss, err := syncMgr.GetSurface(surf)
		if err != nil {
			return nil, fmt.Errorf("wlx/dmabuf: syncobj get_surface: %w", err)
		}
		acqTL, err := NewTimeline(node, syncMgr)
		if err != nil {
			_ = ss.Destroy()
			return nil, err
		}
		s.syncSurf = ss
		s.acquireTL = acqTL
		s.explicit = true
	}
	return s, nil
}

// ExplicitSync reports whether this surface uses wp_linux_drm_syncobj_v1.
func (s *Surface) ExplicitSync() bool { return s != nil && s.explicit }

// RegisterSlot wraps a multi-plane DMA-BUF as a wl_buffer via recoverable async
// import (CreateBuffer) and sets up its per-slot synchronization state
// (dedicated release timeline in explicit mode, or dup'd primary FD +
// wl_buffer.release listener in implicit mode).
func (s *Surface) RegisterSlot(desc BufferDesc) (*Slot, error) {
	if s == nil {
		return nil, wlx.ErrDestroyed
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, wlx.ErrDestroyed
	}
	dm := s.dm
	s.mu.Unlock()

	wlBuf, err := CreateBuffer(dm, desc)
	if err != nil {
		return nil, err
	}
	sl, err := s.registerBufferSlot(wlBuf, desc)
	if err != nil {
		_ = wlBuf.Destroy()
		return nil, err
	}
	return sl, nil
}

// RegisterSlotImmed is like RegisterSlot, but uses roundtrip-free
// CreateBufferImmed (requires zwp_linux_dmabuf_v1 >= 2). Nonfatal compositor
// import failures are not reported by this path.
func (s *Surface) RegisterSlotImmed(desc BufferDesc) (*Slot, error) {
	if s == nil {
		return nil, wlx.ErrDestroyed
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, wlx.ErrDestroyed
	}
	dm := s.dm
	s.mu.Unlock()

	wlBuf, err := CreateBufferImmed(dm, desc)
	if err != nil {
		return nil, err
	}
	sl, err := s.registerBufferSlot(wlBuf, desc)
	if err != nil {
		_ = wlBuf.Destroy()
		return nil, err
	}
	return sl, nil
}

func (s *Surface) registerBufferSlot(wlBuf core.Buffer, desc BufferDesc) (*Slot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, wlx.ErrDestroyed
	}

	sl := &Slot{
		WL:       wlBuf,
		owner:    s,
		explicit: s.explicit,
	}

	if s.explicit {
		relTL, err := NewTimeline(s.node, s.syncMgr)
		if err != nil {
			return nil, err
		}
		sl.releaseTL = relTL
		return sl, nil
	}

	// Retain a CLOEXEC dup for every distinct backing DMA-BUF allocation across
	// planes (single-FD multi-plane modifiers deduplicate to 1 FD; disjoint
	// multi-plane buffers like NV12 keep one FD per backing allocation).
	type fdKey struct {
		dev uint64
		ino uint64
	}
	seen := make(map[fdKey]struct{}, len(desc.Planes))
	for i, pl := range desc.Planes {
		var st unix.Stat_t
		if err := unix.Fstat(pl.FD, &st); err == nil {
			key := fdKey{dev: uint64(st.Dev), ino: st.Ino}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
		}
		dupFD, err := unix.FcntlInt(uintptr(pl.FD), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			for _, f := range sl.dmabufFDs {
				_ = unix.Close(f)
			}
			return nil, fmt.Errorf("wlx/dmabuf: dup plane %d fd: %w", i, err)
		}
		sl.dmabufFDs = append(sl.dmabufFDs, dupFD)
	}
	wlBuf.SetListener(core.BufferListener{
		Release: func() {
			sl.mu.Lock()
			if !sl.destroyed {
				sl.busy = false
				sl.submitted = false
			}
			sl.mu.Unlock()
		},
	})
	return sl, nil
}

func isSyncFileBridgeUnsupported(err error) bool {
	return errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP)
}

func pollDMABufWriteReady(fds []int) (bool, error) {
	var pfds [4]unix.PollFd
	n := min(len(fds), len(pfds))
	for i := 0; i < n; i++ {
		pfds[i] = unix.PollFd{Fd: int32(fds[i]), Events: unix.POLLOUT}
	}
	for {
		_, err := unix.Poll(pfds[:n], 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		for i := 0; i < n; i++ {
			if pfds[i].Revents&unix.POLLOUT == 0 {
				return false, nil
			}
		}
		return true, nil
	}
}

func (s *Surface) validateSlotLocked(sl *Slot, explicit bool, acqTL *Timeline) error {
	if sl.destroyed {
		return wlx.ErrDestroyed
	}
	if sl.owner != s {
		return ErrSlotOwnership
	}
	if sl.explicit != explicit || (explicit && (sl.releaseTL == nil || acqTL == nil)) {
		return fmt.Errorf("%w: synchronization mode mismatch", ErrSlotOwnership)
	}
	return nil
}

// AcquireWaitSyncFile reserves sl for the next frame and optionally returns a
// Linux sync_file FD (caller must close) that the GPU must wait on before
// writing to the buffer. Pass timeout == 0 for a non-blocking poll or < 0 to
// wait indefinitely (explicit sync).
//
// In explicit sync mode, the returned sync_file merges BOTH the compositor's
// release point and the slot's previous producer acquire point (via
// SYNC_IOC_MERGE) so a subsequent GPU submission cannot overwrite the buffer
// even if the compositor discarded the previous frame early.
//
// Returns (fd, ready, err):
//   - ready == false means sl is still owned by the compositor or another
//     in-flight acquisition (caller should pick another slot or dispatch events).
//   - ready == true and fd < 0 means no GPU wait is needed (e.g. first use).
//
// After a ready == true return, the caller owns sl until Present or CancelAcquire.
func (s *Surface) AcquireWaitSyncFile(sl *Slot, timeout time.Duration) (int, bool, error) {
	if s == nil {
		return -1, false, wlx.ErrDestroyed
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return -1, false, wlx.ErrDestroyed
	}
	explicit := s.explicit
	acqTL := s.acquireTL
	s.mu.Unlock()

	if sl == nil {
		return -1, false, fmt.Errorf("%w: nil slot", ErrSlotOwnership)
	}

	sl.mu.Lock()
	defer sl.mu.Unlock()

	if err := s.validateSlotLocked(sl, explicit, acqTL); err != nil {
		return -1, false, err
	}
	if sl.acquired {
		return -1, false, nil
	}

	if explicit {
		if sl.pendingReleasePoint == 0 && sl.pendingAcquirePoint == 0 {
			sl.acquired = true
			sl.submitted = false
			return -1, true, nil
		}
		relFD := -1
		if sl.pendingReleasePoint != 0 {
			var err error
			relFD, err = sl.releaseTL.ExportReleaseSyncFile(sl.pendingReleasePoint, timeout)
			if err != nil {
				if IsTimeout(err) {
					return -1, false, nil
				}
				return -1, false, err
			}
		}
		waitFD := relFD
		if sl.pendingAcquirePoint != 0 {
			acqFD, err := acqTL.ExportPointSyncFile(sl.pendingAcquirePoint, 0)
			if err != nil {
				if relFD >= 0 {
					_ = unix.Close(relFD)
				}
				if IsTimeout(err) {
					return -1, false, nil
				}
				return -1, false, err
			}
			if waitFD < 0 {
				waitFD = acqFD
			} else {
				merged, merr := MergeSyncFiles(waitFD, acqFD)
				_ = unix.Close(waitFD)
				_ = unix.Close(acqFD)
				if merr != nil {
					return -1, false, merr
				}
				waitFD = merged
			}
		}
		// Keep pendingReleasePoint and pendingAcquirePoint intact until Present
		// overwrites them so CancelAcquire preserves both dependencies across
		// cancelled frames.
		sl.acquired = true
		sl.submitted = false
		return waitFD, true, nil
	}

	if sl.busy {
		return -1, false, nil
	}
	mergedFD := -1
	for _, dfd := range sl.dmabufFDs {
		fd, err := ExportDMABufSyncFile(dfd, SyncWrite)
		if err != nil {
			if mergedFD >= 0 {
				_ = unix.Close(mergedFD)
			}
			if isSyncFileBridgeUnsupported(err) {
				ready, perr := pollDMABufWriteReady(sl.dmabufFDs)
				if perr != nil {
					return -1, false, perr
				}
				if !ready {
					return -1, false, nil
				}
				sl.acquired = true
				sl.submitted = false
				return -1, true, nil
			}
			return -1, false, err
		}
		if mergedFD < 0 {
			mergedFD = fd
			continue
		}
		next, merr := MergeSyncFiles(mergedFD, fd)
		_ = unix.Close(mergedFD)
		_ = unix.Close(fd)
		if merr != nil {
			return -1, false, merr
		}
		mergedFD = next
	}
	sl.acquired = true
	sl.submitted = false
	return mergedFD, true, nil
}

// CancelAcquire relinquishes an acquired slot without presenting it, preserving
// any prior explicit release and producer acquire dependencies.
func (s *Surface) CancelAcquire(sl *Slot) {
	if s == nil || sl == nil {
		return
	}
	sl.mu.Lock()
	if sl.owner == s && !sl.destroyed {
		sl.acquired = false
	}
	sl.mu.Unlock()
}

// Present attaches sl to the surface, wires acquire/release synchronization,
// damages the full surface area, and commits.
// sl must belong to s, have been reserved with AcquireWaitSyncFile, and not be
// destroyed or already submitted.
// acquireSyncFileFD is an optional Linux sync_file FD signaled when GPU rendering
// finishes (-1 if already idle/CPU-synchronized). Caller retains ownership of
// acquireSyncFileFD and should close it after Present returns.
func (s *Surface) Present(sl *Slot, width, height int32, acquireSyncFileFD int) error {
	if s == nil {
		return wlx.ErrDestroyed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return wlx.ErrDestroyed
	}
	if sl == nil {
		return fmt.Errorf("%w: nil slot", ErrSlotOwnership)
	}

	sl.mu.Lock()
	defer sl.mu.Unlock()

	if err := s.validateSlotLocked(sl, s.explicit, s.acquireTL); err != nil {
		return err
	}
	if sl.submitted || sl.busy {
		return ErrSlotBusy
	}
	if !sl.acquired {
		return ErrSlotNotAcquired
	}

	// Execute all fallible kernel sync ioctls BEFORE queuing any Wayland
	// requests so a sync failure leaves the surface with zero partial state.
	var acqPt, relPt uint64
	if s.explicit {
		var err error
		if acquireSyncFileFD >= 0 {
			acqPt, err = s.acquireTL.AttachSyncFile(acquireSyncFileFD)
			if err != nil {
				return err
			}
		} else {
			acqPt = s.acquireTL.NextPoint()
			if err := s.node.TimelineSignal([]SyncobjHandle{s.acquireTL.Handle()}, []uint64{acqPt}); err != nil {
				return err
			}
		}
		relPt = sl.releaseTL.NextPoint()
	} else if acquireSyncFileFD >= 0 {
		for _, dfd := range sl.dmabufFDs {
			if err := ImportDMABufSyncFile(dfd, acquireSyncFileFD, SyncWrite); err != nil {
				return err
			}
		}
	}

	if err := s.surf.Attach(sl.WL, 0, 0); err != nil {
		return err
	}
	if s.surf.Version() >= 4 {
		if err := s.surf.DamageBuffer(0, 0, width, height); err != nil {
			return err
		}
	} else if err := s.surf.Damage(0, 0, width, height); err != nil {
		return err
	}
	if s.explicit {
		if err := s.acquireTL.SetAcquirePoint(s.syncSurf, acqPt); err != nil {
			return err
		}
		if err := sl.releaseTL.SetReleasePoint(s.syncSurf, relPt); err != nil {
			return err
		}
	} else {
		// Mark busy before Commit so a concurrent wl_buffer.release cannot be lost.
		sl.busy = true
	}

	if err := s.surf.Commit(); err != nil {
		if !s.explicit {
			sl.busy = false
		}
		return err
	}
	sl.acquired = false
	sl.submitted = true
	if s.explicit {
		sl.pendingReleasePoint = relPt
		sl.pendingAcquirePoint = acqPt
	}
	return nil
}

// DestroySlot releases the Wayland buffer and per-slot sync resources.
// Slots belonging to a different Surface are ignored.
func (s *Surface) DestroySlot(sl *Slot) {
	if s == nil || sl == nil {
		return
	}
	sl.mu.Lock()
	if sl.destroyed || sl.owner != s {
		sl.mu.Unlock()
		return
	}
	sl.destroyed = true
	sl.acquired = false
	sl.submitted = false
	sl.busy = false
	wlBuf := sl.WL
	sl.WL = core.Buffer{}
	relTL := sl.releaseTL
	sl.releaseTL = nil
	fds := sl.dmabufFDs
	sl.dmabufFDs = nil
	sl.mu.Unlock()

	if !wlBuf.IsZero() {
		_ = wlBuf.Destroy()
	}
	if relTL != nil {
		_ = relTL.Close()
	}
	for _, fd := range fds {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
}

// Close tears down surface-level syncobj resources (does not destroy core.Surface).
func (s *Surface) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if !s.syncSurf.IsZero() {
		_ = s.syncSurf.Destroy()
		s.syncSurf = wp.LinuxDrmSyncobjSurfaceV1{}
	}
	if s.acquireTL != nil {
		_ = s.acquireTL.Close()
		s.acquireTL = nil
	}
}
