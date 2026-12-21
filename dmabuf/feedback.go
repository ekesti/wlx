//go:build linux

package dmabuf

import (
	"encoding/binary"
	"fmt"
	"sync"

	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wp"
	"golang.org/x/sys/unix"
)

// FormatModifier pairs a DRM FourCC format with a DRM format modifier.
type FormatModifier struct {
	Format   uint32
	Modifier uint64
}

// Tranche is a prioritized preference group announced by zwp_linux_dmabuf_feedback_v1.
type Tranche struct {
	TargetDevice DevID
	Flags        uint32
	Formats      []FormatModifier
}

// IsScanout reports whether the compositor marked this tranche as scanout-capable.
func (t Tranche) IsScanout() bool {
	return t.Flags&wp.LinuxDmabufFeedbackV1TrancheFlagsScanout != 0
}

// Feedback is an immutable snapshot of compositor DMA-BUF capabilities.
type Feedback struct {
	MainDevice DevID
	Tranches   []Tranche
}

// PreferredDevice returns MainDevice when set (zwp_linux_dmabuf_v1 v4-v5), or
// falls back to the first non-zero sampling tranche device (v6, where
// main_device may be omitted), and finally any non-zero tranche target device.
func (f *Feedback) PreferredDevice() DevID {
	if f == nil {
		return 0
	}
	if f.MainDevice != 0 {
		return f.MainDevice
	}
	for _, tr := range f.Tranches {
		if tr.TargetDevice != 0 && tr.Flags&wp.LinuxDmabufFeedbackV1TrancheFlagsSampling != 0 {
			return tr.TargetDevice
		}
	}
	for _, tr := range f.Tranches {
		if tr.TargetDevice != 0 {
			return tr.TargetDevice
		}
	}
	return 0
}

// ModifiersFor returns deduplicated, priority-ordered DRM format modifiers
// supported for format across all tranches. When targetDev != 0, tranches
// matching targetDev (or unspecified 0) are placed ahead of other devices.
func (f *Feedback) ModifiersFor(format uint32, targetDev DevID) []uint64 {
	if f == nil {
		return nil
	}
	seen := make(map[uint64]struct{})
	var out []uint64
	appendTranche := func(tr Tranche) {
		for _, fm := range tr.Formats {
			if fm.Format != format {
				continue
			}
			if _, dup := seen[fm.Modifier]; !dup {
				seen[fm.Modifier] = struct{}{}
				out = append(out, fm.Modifier)
			}
		}
	}

	if targetDev == 0 {
		for _, tr := range f.Tranches {
			appendTranche(tr)
		}
		return out
	}

	for _, tr := range f.Tranches {
		if tr.TargetDevice == targetDev || tr.TargetDevice == 0 {
			appendTranche(tr)
		}
	}
	for _, tr := range f.Tranches {
		if tr.TargetDevice != targetDev && tr.TargetDevice != 0 {
			appendTranche(tr)
		}
	}
	return out
}

// Supports reports whether (format, modifier) appears in any tranche.
func (f *Feedback) Supports(format uint32, modifier uint64) bool {
	if f == nil {
		return false
	}
	for _, tr := range f.Tranches {
		for _, fm := range tr.Formats {
			if fm.Format == format && fm.Modifier == modifier {
				return true
			}
		}
	}
	return false
}

// FeedbackWatcher subscribes to a zwp_linux_dmabuf_feedback_v1 object (v4+)
// and atomically publishes immutable *Feedback snapshots on every Done event.
type FeedbackWatcher struct {
	mu       sync.RWMutex
	fb       wp.LinuxDmabufFeedbackV1
	onUpdate func(*Feedback)

	current *Feedback

	// Staging state accumulated until Done.
	table      []FormatModifier
	mainDev    DevID
	tranches   []Tranche
	curTarget  DevID
	curFlags   uint32
	curIndices []uint16
}

// WatchDefaultFeedback binds zwp_linux_dmabuf_v1.get_default_feedback (requires v4+).
func WatchDefaultFeedback(dm wp.LinuxDmabufV1, onUpdate func(*Feedback)) (*FeedbackWatcher, error) {
	if dm.Version() < 4 {
		return nil, fmt.Errorf("wlx/dmabuf: feedback requires zwp_linux_dmabuf_v1 >= 4 (bound v%d)", dm.Version())
	}
	fb, err := dm.GetDefaultFeedback()
	if err != nil {
		return nil, err
	}
	return attachFeedbackWatcher(fb, onUpdate), nil
}

// WatchSurfaceFeedback binds zwp_linux_dmabuf_v1.get_surface_feedback (requires v4+).
func WatchSurfaceFeedback(dm wp.LinuxDmabufV1, surf core.Surface, onUpdate func(*Feedback)) (*FeedbackWatcher, error) {
	if dm.Version() < 4 {
		return nil, fmt.Errorf("wlx/dmabuf: feedback requires zwp_linux_dmabuf_v1 >= 4 (bound v%d)", dm.Version())
	}
	fb, err := dm.GetSurfaceFeedback(surf)
	if err != nil {
		return nil, err
	}
	return attachFeedbackWatcher(fb, onUpdate), nil
}

func attachFeedbackWatcher(fb wp.LinuxDmabufFeedbackV1, onUpdate func(*Feedback)) *FeedbackWatcher {
	w := &FeedbackWatcher{
		fb:       fb,
		onUpdate: onUpdate,
	}
	fb.SetListener(wp.LinuxDmabufFeedbackV1Listener{
		Done:        w.handleDone,
		FormatTable: w.handleFormatTable,
		MainDevice: func(device []byte) {
			if dev, ok := ParseDevID(device); ok {
				w.mu.Lock()
				w.mainDev = dev
				w.mu.Unlock()
			}
		},
		TrancheDone: w.handleTrancheDone,
		TrancheTargetDevice: func(device []byte) {
			if dev, ok := ParseDevID(device); ok {
				w.mu.Lock()
				w.curTarget = dev
				w.mu.Unlock()
			}
		},
		TrancheFormats: func(indices []byte) {
			w.mu.Lock()
			for i := 0; i+1 < len(indices); i += 2 {
				w.curIndices = append(w.curIndices, binary.LittleEndian.Uint16(indices[i:i+2]))
			}
			w.mu.Unlock()
		},
		TrancheFlags: func(flags uint32) {
			w.mu.Lock()
			w.curFlags = flags
			w.mu.Unlock()
		},
	})
	return w
}

const maxFormatTableSize = 16 << 20 // 16 MiB cap on compositor-supplied format_table

func readFormatTable(fd int, size uint32) ([]FormatModifier, bool) {
	if fd < 0 || size == 0 || size%16 != 0 || size > maxFormatTableSize {
		return nil, false
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Size < int64(size) {
		return nil, false
	}

	buf := make([]byte, int(size))
	readOff := 0
	for readOff < len(buf) {
		n, err := unix.Pread(fd, buf[readOff:], int64(readOff))
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return nil, false
		}
		if n == 0 {
			return nil, false
		}
		readOff += n
	}

	count := len(buf) / 16
	table := make([]FormatModifier, count)
	for i := 0; i < count; i++ {
		off := i * 16
		table[i] = FormatModifier{
			Format:   binary.LittleEndian.Uint32(buf[off : off+4]),
			Modifier: binary.LittleEndian.Uint64(buf[off+8 : off+16]),
		}
	}
	return table, true
}

func (w *FeedbackWatcher) handleFormatTable(fd int, size uint32) {
	defer func() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}()
	table, ok := readFormatTable(fd, size)

	w.mu.Lock()
	if ok {
		w.table = table
	} else {
		// Invalidate any previous table so subsequent tranche_formats indices
		// cannot silently resolve against stale entries.
		w.table = nil
	}
	w.mu.Unlock()
}

func (w *FeedbackWatcher) handleTrancheDone() {
	w.mu.Lock()
	tr := Tranche{
		TargetDevice: w.curTarget,
		Flags:        w.curFlags,
		Formats:      make([]FormatModifier, 0, len(w.curIndices)),
	}
	for _, idx := range w.curIndices {
		if int(idx) < len(w.table) {
			tr.Formats = append(tr.Formats, w.table[idx])
		}
	}
	w.tranches = append(w.tranches, tr)
	w.curTarget = 0
	w.curFlags = 0
	w.curIndices = w.curIndices[:0]
	w.mu.Unlock()
}

func (w *FeedbackWatcher) handleDone() {
	w.mu.Lock()
	snap := &Feedback{
		MainDevice: w.mainDev,
		Tranches:   append([]Tranche(nil), w.tranches...),
	}
	w.current = snap
	w.tranches = w.tranches[:0]
	w.curTarget = 0
	w.curFlags = 0
	w.curIndices = w.curIndices[:0]
	cb := w.onUpdate
	w.mu.Unlock()

	if cb != nil {
		cb(snap)
	}
}

// Current returns the most recently completed Feedback snapshot (or nil before Done).
func (w *FeedbackWatcher) Current() *Feedback {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.current
}

// Close destroys the underlying zwp_linux_dmabuf_feedback_v1 object.
func (w *FeedbackWatcher) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	fb := w.fb
	w.fb = wp.LinuxDmabufFeedbackV1{}
	w.mu.Unlock()
	if fb.IsZero() {
		return nil
	}
	return fb.Destroy()
}
