//go:build linux && (amd64 || arm64)

package dmabuf

import (
	"fmt"
	"sync"
	"time"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"golang.org/x/sys/unix"
)

// Slot represents a single GPU-allocated DMA-BUF registered on a Surface.
type Slot struct {
	WL core.Buffer

	mu                  sync.Mutex
	primaryFD           int
	releaseTL           *Timeline
	pendingReleasePoint uint64
	busy                bool
	destroyed           bool
}

// Busy reports whether the compositor still owns this slot under implicit sync.
func (sl *Slot) Busy() bool {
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
func (s *Surface) ExplicitSync() bool { return s.explicit }

// RegisterSlot wraps a multi-plane DMA-BUF as a wl_buffer and sets up its
// per-slot synchronization state (dedicated release timeline in explicit mode,
// or dup'd primary FD + wl_buffer.release listener in implicit mode).
func (s *Surface) RegisterSlot(desc BufferDesc) (*Slot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, wlx.ErrDestroyed
	}
	wlBuf, err := CreateBufferImmed(s.dm, desc)
	if err != nil {
		return nil, err
	}

	sl := &Slot{
		WL:        wlBuf,
		primaryFD: -1,
	}

	if s.explicit {
		relTL, err := NewTimeline(s.node, s.syncMgr)
		if err != nil {
			_ = wlBuf.Destroy()
			return nil, err
		}
		sl.releaseTL = relTL
		return sl, nil
	}

	dupFD, err := unix.FcntlInt(uintptr(desc.Planes[0].FD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		_ = wlBuf.Destroy()
		return nil, fmt.Errorf("wlx/dmabuf: dup primary fd: %w", err)
	}
	sl.primaryFD = dupFD
	wlBuf.SetListener(core.BufferListener{
		Release: func() {
			sl.mu.Lock()
			sl.busy = false
			sl.mu.Unlock()
		},
	})
	return sl, nil
}

// AcquireWaitSyncFile checks whether sl is ready to be rendered into again and
// optionally returns a Linux sync_file FD (caller must close) that the GPU must
// wait on before writing to the buffer. Pass timeout == 0 for a non-blocking
// poll or < 0 to wait indefinitely (explicit sync).
//
// Returns (fd, ready, err):
//   - ready == false means the compositor still owns sl (caller should pick
//     another slot or dispatch more events).
//   - ready == true and fd < 0 means no GPU wait is needed (e.g. first use).
func (s *Surface) AcquireWaitSyncFile(sl *Slot, timeout time.Duration) (int, bool, error) {
	sl.mu.Lock()
	defer sl.mu.Unlock()

	if sl.destroyed {
		return -1, false, fmt.Errorf("wlx/dmabuf: slot destroyed")
	}

	if s.explicit {
		if sl.pendingReleasePoint == 0 {
			return -1, true, nil
		}
		fd, err := sl.releaseTL.ExportReleaseSyncFile(sl.pendingReleasePoint, timeout)
		if err != nil {
			if IsTimeout(err) {
				return -1, false, nil
			}
			return -1, false, err
		}
		sl.pendingReleasePoint = 0
		return fd, true, nil
	}

	if sl.busy {
		return -1, false, nil
	}
	fd, err := ExportDMABufSyncFile(sl.primaryFD, SyncWrite)
	if err != nil {
		// Older kernels (< 5.20) or drivers without DMA_BUF_IOCTL_EXPORT_SYNC_FILE:
		// wl_buffer.release already fired, so proceed without an explicit wait FD.
		return -1, true, nil
	}
	return fd, true, nil
}

// Present attaches sl to the surface, wires acquire/release synchronization,
// damages the full surface area, and commits.
// acquireSyncFileFD is an optional Linux sync_file FD signaled when GPU rendering
// finishes (-1 if already idle/CPU-synchronized). Caller retains ownership of
// acquireSyncFileFD and should close it after Present returns.
func (s *Surface) Present(sl *Slot, width, height int32, acquireSyncFileFD int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return wlx.ErrDestroyed
	}

	sl.mu.Lock()
	defer sl.mu.Unlock()

	if sl.destroyed {
		return fmt.Errorf("wlx/dmabuf: slot destroyed")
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
		if err := ImportDMABufSyncFile(sl.primaryFD, acquireSyncFileFD, SyncWrite); err != nil {
			return err
		}
	}

	if err := s.surf.Attach(sl.WL, 0, 0); err != nil {
		return err
	}
	if err := s.surf.DamageBuffer(0, 0, width, height); err != nil {
		return err
	}
	if s.explicit {
		if err := s.acquireTL.SetAcquirePoint(s.syncSurf, acqPt); err != nil {
			return err
		}
		if err := sl.releaseTL.SetReleasePoint(s.syncSurf, relPt); err != nil {
			return err
		}
	}

	if err := s.surf.Commit(); err != nil {
		return err
	}
	if s.explicit {
		sl.pendingReleasePoint = relPt
	} else {
		sl.busy = true
	}
	return nil
}

// DestroySlot releases the Wayland buffer and per-slot sync resources.
func (s *Surface) DestroySlot(sl *Slot) {
	if sl == nil {
		return
	}
	sl.mu.Lock()
	if sl.destroyed {
		sl.mu.Unlock()
		return
	}
	sl.destroyed = true
	wlBuf := sl.WL
	sl.WL = core.Buffer{}
	relTL := sl.releaseTL
	sl.releaseTL = nil
	pfd := sl.primaryFD
	sl.primaryFD = -1
	sl.mu.Unlock()

	if !wlBuf.IsZero() {
		_ = wlBuf.Destroy()
	}
	if relTL != nil {
		_ = relTL.Close()
	}
	if pfd >= 0 {
		_ = unix.Close(pfd)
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
