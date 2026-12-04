//go:build linux

// Package dmabuf implements Wayland zwp_linux_dmabuf_v1 format/modifier
// negotiation, multi-plane wl_buffer creation, wp_linux_drm_syncobj_v1 explicit
// synchronization, and pure-Go Linux DRM syncobj / dma-buf sync_file ioctls.
package dmabuf

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wp"
	"golang.org/x/sys/unix"
)

// FourCC encodes a 4-character DRM pixel format code (little-endian).
func FourCC(a, b, c, d byte) uint32 {
	return uint32(a) | uint32(b)<<8 | uint32(c)<<16 | uint32(d)<<24
}

// Common DRM FourCC pixel formats.
// Note that DRM FourCC byte order is little-endian reversed relative to Vulkan
// component order (e.g., FormatABGR8888 matches VK_FORMAT_R8G8B8A8_UNORM and
// FormatARGB8888 matches VK_FORMAT_B8G8R8A8_UNORM).
var (
	FormatXRGB8888      = FourCC('X', 'R', '2', '4')
	FormatARGB8888      = FourCC('A', 'R', '2', '4')
	FormatXBGR8888      = FourCC('X', 'B', '2', '4')
	FormatABGR8888      = FourCC('A', 'B', '2', '4')
	FormatXRGB2101010   = FourCC('X', 'R', '3', '0')
	FormatARGB2101010   = FourCC('A', 'R', '3', '0')
	FormatXBGR2101010   = FourCC('X', 'B', '3', '0')
	FormatABGR2101010   = FourCC('A', 'B', '3', '0')
	FormatXBGR16161616F = FourCC('X', 'B', '4', 'H')
	FormatABGR16161616F = FourCC('A', 'B', '4', 'H')
)

// FormatName returns a human-readable 4-char DRM FourCC string.
func FormatName(f uint32) string {
	b := [4]byte{byte(f), byte(f >> 8), byte(f >> 16), byte(f >> 24)}
	return string(b[:])
}

// Common DRM format modifiers.
const (
	ModifierLinear  uint64 = 0
	ModifierInvalid uint64 = 0x00ffffffffffffff
)

// DevID represents a Linux dev_t value transmitted in zwp_linux_dmabuf_feedback_v1
// main_device / tranche_target_device arrays.
type DevID uint64

// ParseDevID decodes a dev_t from a Wayland wl_array payload.
func ParseDevID(b []byte) (DevID, bool) {
	if len(b) == 8 {
		return DevID(binary.LittleEndian.Uint64(b)), true
	}
	if len(b) == 4 {
		return DevID(binary.LittleEndian.Uint32(b)), true
	}
	return 0, false
}

func (d DevID) Major() uint32 { return unix.Major(uint64(d)) }
func (d DevID) Minor() uint32 { return unix.Minor(uint64(d)) }

func (d DevID) String() string {
	return fmt.Sprintf("%d:%d", d.Major(), d.Minor())
}

// FindRenderNode resolves the /dev/dri/renderD* node corresponding to dev.
// Compositors often report a primary card node (e.g. 226:1 = card1) in
// main_device; FindRenderNode matches both direct render nodes and primary
// card nodes via /sys/dev/char/<major>:<minor>/device/drm/renderD*.
func FindRenderNode(dev DevID) (string, error) {
	renders, _ := filepath.Glob("/dev/dri/renderD*")
	for _, p := range renders {
		var st unix.Stat_t
		if err := unix.Stat(p, &st); err == nil && DevID(st.Rdev) == dev {
			return p, nil
		}
	}

	sysDir := fmt.Sprintf("/sys/dev/char/%d:%d/device/drm", dev.Major(), dev.Minor())
	if entries, err := os.ReadDir(sysDir); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "renderD") {
				cand := filepath.Join("/dev/dri", e.Name())
				if _, serr := os.Stat(cand); serr == nil {
					return cand, nil
				}
			}
		}
	}

	if dev == 0 && len(renders) > 0 {
		return renders[0], nil
	}
	return "", fmt.Errorf("wlx/dmabuf: no DRM render node found for device %s", dev)
}

// Plane describes a single memory plane of a DMA-BUF image.
// Compressed DRM modifiers (such as Intel CCS or AMD DCC) have multiple planes.
type Plane struct {
	FD     int
	Offset uint32
	Stride uint32
}

// BufferDesc describes a multi-plane DMA-BUF to wrap as a Wayland wl_buffer.
type BufferDesc struct {
	Width    int32
	Height   int32
	Format   uint32
	Modifier uint64
	Planes   []Plane
	Flags    uint32
}

// CreateBufferImmed wraps a DMA-BUF as a wl_buffer without a roundtrip using
// zwp_linux_buffer_params_v1.create_immed (requires zwp_linux_dmabuf_v1 >= 2).
// The temporary params object is destroyed immediately after creating the buffer.
func CreateBufferImmed(dm wp.LinuxDmabufV1, desc BufferDesc) (core.Buffer, error) {
	if dm.Version() < 2 {
		return core.Buffer{}, fmt.Errorf("wlx/dmabuf: create_immed requires zwp_linux_dmabuf_v1 >= 2 (bound v%d)", dm.Version())
	}
	if desc.Width <= 0 || desc.Height <= 0 || len(desc.Planes) == 0 || len(desc.Planes) > 4 {
		return core.Buffer{}, fmt.Errorf("wlx/dmabuf: invalid buffer desc %dx%d planes=%d (must be 1..4)", desc.Width, desc.Height, len(desc.Planes))
	}

	params, err := dm.CreateParams()
	if err != nil {
		return core.Buffer{}, fmt.Errorf("wlx/dmabuf: create_params: %w", err)
	}
	defer func() { _ = params.Destroy() }()

	modHi := uint32(desc.Modifier >> 32)
	modLo := uint32(desc.Modifier)
	for i, pl := range desc.Planes {
		if pl.FD < 0 {
			return core.Buffer{}, fmt.Errorf("wlx/dmabuf: plane %d has invalid fd %d", i, pl.FD)
		}
		if err := params.Add(pl.FD, uint32(i), pl.Offset, pl.Stride, modHi, modLo); err != nil {
			return core.Buffer{}, fmt.Errorf("wlx/dmabuf: params.add plane %d: %w", i, err)
		}
	}

	buf, err := params.CreateImmed(desc.Width, desc.Height, desc.Format, desc.Flags)
	if err != nil {
		return core.Buffer{}, fmt.Errorf("wlx/dmabuf: create_immed: %w", err)
	}
	return buf, nil
}
