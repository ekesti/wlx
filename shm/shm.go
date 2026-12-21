//go:build linux

// Package shm provides memfd-backed wl_shm_pool and multi-buffered wl_buffer
// helpers for CPU/software rendering over either wlx/wire or wlx/sys.
package shm

import (
	"errors"
	"fmt"
	"image"
	"math"
	"sync"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	"golang.org/x/sys/unix"
)

// ErrBusy is returned by Ring.Present and Ring.PresentOffset when every buffer
// slot in the ring is currently busy (awaiting wl_buffer.release) or checked out.
var ErrBusy = errors.New("wlx/shm: all ring buffers are busy")

// Pool is a growable memfd-backed wl_shm_pool.
type Pool struct {
	fd       int
	fileSize int
	mem      []byte
	pool     core.ShmPool
}

// NewPool allocates an anonymous memfd of size bytes, seals it against
// shrinking (F_SEAL_SHRINK) before sharing with the compositor, mmaps it
// read/write, and creates a Wayland wl_shm_pool on shm.
func NewPool(shm core.Shm, size int) (*Pool, error) {
	if size <= 0 || size > math.MaxInt32 {
		return nil, fmt.Errorf("wlx/shm: invalid pool size %d", size)
	}
	fd, err := unix.MemfdCreate("wlx-shm", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, fmt.Errorf("wlx/shm: memfd_create: %w", err)
	}
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/shm: ftruncate(%d): %w", size, err)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/shm: fcntl(F_ADD_SEALS, F_SEAL_SHRINK): %w", err)
	}
	mem, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/shm: mmap(%d): %w", size, err)
	}
	wlPool, err := shm.CreatePool(fd, int32(size))
	if err != nil {
		_ = unix.Munmap(mem)
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/shm: wl_shm.create_pool: %w", err)
	}
	return &Pool{fd: fd, fileSize: size, mem: mem, pool: wlPool}, nil
}

// Bytes returns the mapped backing memory of the pool.
// The returned slice is only valid until the next Resize or Close call.
func (p *Pool) Bytes() []byte { return p.mem }

// Size returns the current byte size of the pool.
func (p *Pool) Size() int { return len(p.mem) }

// Resize grows the pool to newSize bytes. Per Wayland spec, a wl_shm_pool can
// only grow; calling Resize with newSize <= Size() is a no-op.
// If the protocol resize fails, the previous mapping and published Size()
// remain intact so callers can safely continue using the pool or retry.
func (p *Pool) Resize(newSize int) error {
	if p == nil || p.fd < 0 || p.pool.IsZero() {
		return wlx.ErrDestroyed
	}
	if newSize <= len(p.mem) {
		return nil
	}
	if newSize > math.MaxInt32 {
		return fmt.Errorf("wlx/shm: pool size %d exceeds int32", newSize)
	}
	if newSize > p.fileSize {
		if err := unix.Ftruncate(p.fd, int64(newSize)); err != nil {
			return fmt.Errorf("wlx/shm: ftruncate(%d): %w", newSize, err)
		}
		p.fileSize = newSize
	}
	mem, err := unix.Mmap(p.fd, 0, newSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("wlx/shm: remap(%d): %w", newSize, err)
	}
	if err := p.pool.Resize(int32(newSize)); err != nil {
		_ = unix.Munmap(mem)
		return fmt.Errorf("wlx/shm: wl_shm_pool.resize: %w", err)
	}
	old := p.mem
	p.mem = mem
	if old != nil {
		_ = unix.Munmap(old)
	}
	return nil
}

// CreateBuffer creates a wl_buffer referencing a region of this pool.
func (p *Pool) CreateBuffer(offset, width, height, stride int32, format uint32) (core.Buffer, error) {
	return p.pool.CreateBuffer(offset, width, height, stride, format)
}

// Close destroys the wl_shm_pool, unmaps memory, and closes the memfd.
func (p *Pool) Close() error {
	if p == nil {
		return nil
	}
	if !p.pool.IsZero() {
		_ = p.pool.Destroy()
		p.pool = core.ShmPool{}
	}
	if p.mem != nil {
		_ = unix.Munmap(p.mem)
		p.mem = nil
	}
	if p.fd >= 0 {
		err := unix.Close(p.fd)
		p.fd = -1
		p.fileSize = 0
		return err
	}
	return nil
}

// Buffer is a single reusable SHM frame owned by a Ring.
type Buffer struct {
	WL     core.Buffer
	Width  int32
	Height int32
	Stride int32
	Format uint32

	pool      *Pool
	inUse     bool // checked out by CPU writer via Ring.Acquire
	busy      bool // owned by compositor until wl_buffer.release
	retired   bool
	destroyed bool
}

// Pixels returns the writable pixel slice for this buffer.
func (b *Buffer) Pixels() []byte {
	if b == nil || b.pool == nil {
		return nil
	}
	n := int(b.Stride) * int(b.Height)
	if n > len(b.pool.mem) {
		return nil
	}
	return b.pool.mem[:n]
}

// Ring manages a small ring of SHM buffers with automatic wl_buffer.release
// tracking and safe teardown across window resizes.
type Ring struct {
	mu        sync.Mutex
	shm       core.Shm
	maxSlots  int
	closed    bool
	slots     []*Buffer
	onRelease func()
}

// SetOnRelease registers an optional callback invoked when the compositor
// releases a committed buffer slot back to the ring. Callers that receive
// ErrBusy from Present can retry submitting the latest frame here.
func (r *Ring) SetOnRelease(fn func()) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.onRelease = fn
	r.mu.Unlock()
}

func bytesPerPixel(format uint32) (int64, bool) {
	switch format {
	case core.ShmFormatArgb8888, core.ShmFormatXrgb8888,
		core.ShmFormatAbgr8888, core.ShmFormatXbgr8888,
		core.ShmFormatRgba8888, core.ShmFormatRgbx8888,
		core.ShmFormatBgra8888, core.ShmFormatBgrx8888,
		core.ShmFormatXrgb2101010, core.ShmFormatXbgr2101010,
		core.ShmFormatRgbx1010102, core.ShmFormatBgrx1010102,
		core.ShmFormatArgb2101010, core.ShmFormatAbgr2101010,
		core.ShmFormatRgba1010102, core.ShmFormatBgra1010102:
		return 4, true
	case core.ShmFormatXrgb16161616f, core.ShmFormatXbgr16161616f,
		core.ShmFormatArgb16161616f, core.ShmFormatAbgr16161616f,
		core.ShmFormatXrgb16161616, core.ShmFormatXbgr16161616,
		core.ShmFormatArgb16161616, core.ShmFormatAbgr16161616:
		return 8, true
	case core.ShmFormatRgb888, core.ShmFormatBgr888:
		return 3, true
	case core.ShmFormatRgb565, core.ShmFormatBgr565,
		core.ShmFormatXrgb4444, core.ShmFormatXbgr4444,
		core.ShmFormatRgbx4444, core.ShmFormatBgrx4444,
		core.ShmFormatArgb4444, core.ShmFormatAbgr4444,
		core.ShmFormatRgba4444, core.ShmFormatBgra4444,
		core.ShmFormatXrgb1555, core.ShmFormatXbgr1555,
		core.ShmFormatRgbx5551, core.ShmFormatBgrx5551,
		core.ShmFormatArgb1555, core.ShmFormatAbgr1555,
		core.ShmFormatRgba5551, core.ShmFormatBgra5551:
		return 2, true
	default:
		return 0, false
	}
}

// NewRing creates an SHM buffer ring on shm. maxSlots defaults to 3 if <= 0.
func NewRing(shm core.Shm, maxSlots int) *Ring {
	if maxSlots <= 0 {
		maxSlots = 3
	}
	return &Ring{shm: shm, maxSlots: maxSlots}
}

func (r *Ring) maxTotalSlots() int {
	if r.maxSlots > math.MaxInt/2 {
		return math.MaxInt
	}
	return r.maxSlots * 2
}

// Acquire reserves an idle Buffer matching (width, height, format), creating one
// up to maxSlots active slots (and 2*maxSlots total live slots including retired
// buffers still awaiting wl_buffer.release) if needed. Returns nil if the ring
// budget is currently exhausted.
//
// After drawing into buf.Pixels() and attaching buf.WL to a wl_surface, call
// MarkCommitted(buf) right before wl_surface.commit so compositor ownership is
// recorded before wl_buffer.release can arrive. If the frame is abandoned or
// commit fails, call Cancel(buf).
func (r *Ring) Acquire(width, height int32, format uint32) (*Buffer, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("wlx/shm: invalid dimensions %dx%d", width, height)
	}
	bpp, ok := bytesPerPixel(format)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported wl_shm format %#x", wlx.ErrUnsupported, format)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, wlx.ErrDestroyed
	}

	// Retire buffers with mismatched geometry/format; destroy only ones neither
	// held by a writer nor owned by the compositor.
	kept := r.slots[:0]
	for _, b := range r.slots {
		if b.Width != width || b.Height != height || b.Format != format {
			b.retired = true
			if !b.busy && !b.inUse {
				destroyBufferLocked(b)
				continue
			}
		}
		kept = append(kept, b)
	}
	clear(r.slots[len(kept):])
	r.slots = kept

	// Look for an idle matching buffer.
	activeCount := 0
	for _, b := range r.slots {
		if b.retired {
			continue
		}
		activeCount++
		if !b.busy && !b.inUse {
			b.inUse = true
			return b, nil
		}
	}

	// Bound both active-generation slots and total live slots across retired +
	// active generations so rapid resizes with unreleased buffers apply
	// backpressure instead of leaking pools, mappings, and FDs.
	if activeCount >= r.maxSlots || len(r.slots) >= r.maxTotalSlots() {
		return nil, nil
	}

	stride64 := int64(width) * bpp
	size64 := stride64 * int64(height)
	if stride64 > math.MaxInt32 || size64 <= 0 || size64 > math.MaxInt32 {
		return nil, fmt.Errorf("wlx/shm: dimensions %dx%d overflow wl_shm_pool size", width, height)
	}
	stride := int32(stride64)
	size := int(size64)
	pool, err := NewPool(r.shm, size)
	if err != nil {
		return nil, err
	}
	wlBuf, err := pool.CreateBuffer(0, width, height, stride, format)
	if err != nil {
		_ = pool.Close()
		return nil, err
	}

	b := &Buffer{
		WL:     wlBuf,
		Width:  width,
		Height: height,
		Stride: stride,
		Format: format,
		pool:   pool,
		inUse:  true,
	}
	wlBuf.SetListener(core.BufferListener{
		Release: func() {
			r.handleRelease(b)
		},
	})
	r.slots = append(r.slots, b)
	return b, nil
}

// MarkCommitted transfers b from CPU-writer ownership to compositor ownership
// until wl_buffer.release fires. Call immediately before wl_surface.commit.
func (r *Ring) MarkCommitted(b *Buffer) {
	if b == nil {
		return
	}
	r.mu.Lock()
	b.inUse = false
	if r.closed {
		r.removeAndDestroyLocked(b)
		r.mu.Unlock()
		return
	}
	b.busy = true
	r.mu.Unlock()
}

// Cancel relinquishes an acquired Buffer that was not committed (or whose commit
// failed), destroying it if it was retired in the meantime.
func (r *Ring) Cancel(b *Buffer) {
	if b == nil {
		return
	}
	r.mu.Lock()
	b.inUse = false
	b.busy = false
	if b.retired && !b.destroyed {
		r.removeAndDestroyLocked(b)
	}
	r.mu.Unlock()
}

func (r *Ring) removeAndDestroyLocked(b *Buffer) {
	for i, s := range r.slots {
		if s == b {
			copy(r.slots[i:], r.slots[i+1:])
			r.slots[len(r.slots)-1] = nil
			r.slots = r.slots[:len(r.slots)-1]
			break
		}
	}
	destroyBufferLocked(b)
}

func (r *Ring) handleRelease(b *Buffer) {
	r.mu.Lock()
	b.busy = false
	if b.retired && !b.inUse && !b.destroyed {
		r.removeAndDestroyLocked(b)
	}
	cb := r.onRelease
	closed := r.closed
	r.mu.Unlock()
	if !closed && cb != nil {
		cb()
	}
}

// Present copies BGRA/BGRX pixels (XRGB8888 when opaque, ARGB8888 otherwise)
// into an acquired ring slot, attaches it to surface, marks damage (using
// damage_buffer on wl_surface v4+ and full-surface damage on earlier versions
// or when damage is empty), and commits surface.
// Returns ErrBusy if every ring slot is currently owned by the compositor.
func (r *Ring) Present(surface core.Surface, pix []byte, stride, width, height int, opaque bool, damage []image.Rectangle) error {
	return r.PresentOffset(surface, pix, stride, width, height, 0, 0, opaque, damage)
}

// PresentOffset is like Present, additionally applying a surface-local attachment
// offset (using wl_surface.offset on v5+ or attach(dx, dy) on earlier versions).
func (r *Ring) PresentOffset(surface core.Surface, pix []byte, stride, width, height, offX, offY int, opaque bool, damage []image.Rectangle) error {
	if r == nil || surface.IsZero() {
		return wlx.ErrDestroyed
	}
	if width <= 0 || height <= 0 || width > math.MaxInt32 || height > math.MaxInt32 {
		return fmt.Errorf("wlx/shm: invalid dimensions %dx%d", width, height)
	}
	rowBytes64 := int64(width) * 4
	if rowBytes64 > math.MaxInt32 || int64(stride) < rowBytes64 {
		return fmt.Errorf("wlx/shm: stride %d smaller than row width %d", stride, rowBytes64)
	}
	rowBytes := int(rowBytes64)
	if height > 1 && stride > (math.MaxInt-rowBytes)/(height-1) {
		return fmt.Errorf("wlx/shm: stride %d overflows buffer size for height %d", stride, height)
	}
	required := (height-1)*stride + rowBytes
	if len(pix) < required {
		return fmt.Errorf("wlx/shm: pixel buffer len %d smaller than required %d", len(pix), required)
	}

	format := uint32(core.ShmFormatArgb8888)
	if opaque {
		format = core.ShmFormatXrgb8888
	}
	buf, err := r.Acquire(int32(width), int32(height), format)
	if err != nil {
		return err
	}
	if buf == nil {
		return ErrBusy
	}
	committed := false
	defer func() {
		if !committed {
			r.Cancel(buf)
		}
	}()

	dst := buf.Pixels()
	if stride == rowBytes {
		copy(dst[:rowBytes*height], pix[:rowBytes*height])
	} else {
		dstStride := int(buf.Stride)
		for y := range height {
			srcOff := y * stride
			dstOff := y * dstStride
			copy(dst[dstOff:dstOff+rowBytes], pix[srcOff:srcOff+rowBytes])
		}
	}

	surfVer := surface.Version()
	if (offX != 0 || offY != 0) && surfVer >= 5 {
		if err := surface.Attach(buf.WL, 0, 0); err != nil {
			return err
		}
		if err := surface.Offset(int32(offX), int32(offY)); err != nil {
			return err
		}
	} else {
		if err := surface.Attach(buf.WL, int32(offX), int32(offY)); err != nil {
			return err
		}
	}
	if surfVer >= 4 {
		if len(damage) == 0 {
			if err := surface.DamageBuffer(0, 0, int32(width), int32(height)); err != nil {
				return err
			}
		} else {
			for _, rect := range damage {
				if rect.Empty() {
					continue
				}
				if err := surface.DamageBuffer(int32(rect.Min.X), int32(rect.Min.Y), int32(rect.Dx()), int32(rect.Dy())); err != nil {
					return err
				}
			}
		}
	} else {
		// wl_surface.damage expects surface-local coordinates, while damage rects
		// are in buffer pixels; emit full-surface damage so HiDPI v3 surfaces
		// never drop updates outside surface bounds.
		if err := surface.Damage(0, 0, math.MaxInt32, math.MaxInt32); err != nil {
			return err
		}
	}
	r.MarkCommitted(buf)
	if err := surface.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// Close destroys idle/compositor-owned buffers and retires any buffer currently
// checked out by a writer so its mapping stays valid until Cancel/MarkCommitted.
func (r *Ring) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	kept := r.slots[:0]
	for _, b := range r.slots {
		b.retired = true
		if b.inUse {
			kept = append(kept, b)
		} else {
			destroyBufferLocked(b)
		}
	}
	clear(r.slots[len(kept):])
	r.slots = kept
	r.mu.Unlock()
}

func destroyBufferLocked(b *Buffer) {
	if b.destroyed {
		return
	}
	b.destroyed = true
	if !b.WL.IsZero() {
		_ = b.WL.Destroy()
		b.WL = core.Buffer{}
	}
	if b.pool != nil {
		_ = b.pool.Close()
		b.pool = nil
	}
}
