//go:build linux

// Package output tracks Wayland wl_output and zxdg_output_v1 globals,
// aggregating physical geometry, logical layout, rotation, scale, and refresh rate.
package output

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/xdg"
)

// Info holds the aggregated state of a bound wl_output and its optional zxdg_output_v1.
type Info struct {
	NameID    uint32
	Output    core.Output
	XdgOutput xdg.OutputV1

	Connector string
	Label     string
	X, Y      int
	Width     int
	Height    int
	Transform int32
	Scale     int32
	RefreshHz float64

	LogicalX   int
	LogicalY   int
	LogicalW   int
	LogicalH   int
	HasLogical bool
}

// RotationDegrees converts the Wayland wl_output::transform enum (which defines
// 90 and 270 counterclockwise) into clockwise rotation degrees (0, 90, 180, or 270).
func (o *Info) RotationDegrees() int {
	switch o.Transform {
	case 1, 5: // 90 CCW, flipped_90 CCW -> 270 CW
		return 270
	case 2, 6: // 180, flipped_180
		return 180
	case 3, 7: // 270 CCW, flipped_270 CCW -> 90 CW
		return 90
	default:
		return 0
	}
}

// LogicalBounds returns the display position and size in logical DIP coordinates,
// preferring zxdg_output_v1 logical geometry when available and accounting for
// transform rotation and integer scale otherwise.
func (o *Info) LogicalBounds() (x, y, w, h int) {
	if o.HasLogical && o.LogicalW > 0 && o.LogicalH > 0 {
		return o.LogicalX, o.LogicalY, o.LogicalW, o.LogicalH
	}
	physW, physH := o.Width, o.Height
	if rot := o.RotationDegrees(); rot == 90 || rot == 270 {
		physW, physH = physH, physW
	}
	w, h = physW, physH
	if o.Scale > 1 {
		w /= int(o.Scale)
		h /= int(o.Scale)
	}
	return o.X, o.Y, w, h
}

// ScaleFactor returns the effective display scale factor (fractional when
// zxdg_output_v1 logical size and physical mode are both known).
func (o *Info) ScaleFactor() float64 {
	physW := o.Width
	if rot := o.RotationDegrees(); rot == 90 || rot == 270 {
		physW = o.Height
	}
	if o.HasLogical && o.LogicalW > 0 && physW > 0 {
		return float64(physW) / float64(o.LogicalW)
	}
	return float64(max(o.Scale, 1))
}

// IsInternal reports whether the output connector name looks like a built-in laptop/tablet panel.
func (o *Info) IsInternal() bool {
	upper := strings.ToUpper(o.Connector)
	return strings.HasPrefix(upper, "EDP") || strings.HasPrefix(upper, "LVDS") || strings.HasPrefix(upper, "DSI")
}

// Handler receives notifications when output state changes or an output is removed.
type Handler struct {
	OnDone   func(info *Info)
	OnRemove func(outputID uint32)
}

// Manager tracks bound wl_output globals and automatically attaches zxdg_output_v1.
type Manager struct {
	conn         wlx.Transport
	handler      Handler
	xdgOutputMgr xdg.OutputManagerV1
	outputs      map[uint32]*Info
	closed       bool
}

// New creates a Manager bound to conn.
func New(conn wlx.Transport, handler Handler) *Manager {
	return &Manager{
		conn:    conn,
		handler: handler,
		outputs: map[uint32]*Info{},
	}
}

// HandleGlobal binds wl_output and zxdg_output_manager_v1 globals from wl_registry.global.
// Returns true if the global was handled.
func (m *Manager) HandleGlobal(reg core.Registry, name uint32, iface string, ver uint32) bool {
	if m.closed {
		return false
	}
	switch iface {
	case core.OutputInterface.Name:
		obj, err := reg.Bind(name, &core.OutputInterface, wlx.ClampVersion(m.conn, &core.OutputInterface, ver, 4))
		if err != nil {
			return true
		}
		out := core.OutputFromObject(obj)
		info := &Info{NameID: name, Output: out, Scale: 1}
		m.outputs[out.ID()] = info
		out.SetListener(core.OutputListener{
			Geometry: func(x, y, _, _, _ int32, _, model string, transform int32) {
				info.X = int(x)
				info.Y = int(y)
				if model != "" && info.Label == "" {
					info.Label = model
				}
				info.Transform = transform
			},
			Mode: func(flags uint32, width, height, refresh int32) {
				if flags&core.OutputModeCurrent != 0 {
					info.Width = int(width)
					info.Height = int(height)
					info.RefreshHz = float64(refresh) / 1000.0
				}
			},
			Done: func() {
				if m.handler.OnDone != nil {
					m.handler.OnDone(info)
				}
			},
			Scale: func(factor int32) {
				if factor > 0 {
					info.Scale = factor
				}
			},
			Name: func(connector string) {
				if connector != "" {
					info.Connector = connector
					if info.Label == "" {
						info.Label = connector
					}
				}
			},
			Description: func(desc string) {
				if desc != "" {
					info.Label = desc
				}
			},
		})
		m.attachXdgOutput(info)
		return true

	case xdg.OutputManagerV1Interface.Name:
		obj, err := reg.Bind(name, &xdg.OutputManagerV1Interface, wlx.ClampVersion(m.conn, &xdg.OutputManagerV1Interface, ver, 3))
		if err != nil {
			return true
		}
		m.xdgOutputMgr = xdg.OutputManagerV1FromObject(obj)
		for _, info := range m.outputs {
			m.attachXdgOutput(info)
		}
		return true

	default:
		return false
	}
}

// HandleGlobalRemove removes and releases the output matching registry name.
func (m *Manager) HandleGlobalRemove(name uint32) {
	if m.closed {
		return
	}
	for id, info := range m.outputs {
		if info.NameID != name {
			continue
		}
		delete(m.outputs, id)
		releaseOutputInfo(info)
		if m.handler.OnRemove != nil {
			m.handler.OnRemove(id)
		}
		return
	}
}

func releaseOutputInfo(info *Info) {
	if info == nil {
		return
	}
	if !info.XdgOutput.IsZero() {
		_ = info.XdgOutput.Destroy()
		info.XdgOutput = xdg.OutputV1{}
	}
	if !info.Output.IsZero() {
		if info.Output.Version() >= 3 {
			_ = info.Output.Release()
		} else {
			info.Output.DestroyProxy()
		}
		info.Output = core.Output{}
	}
}

func (m *Manager) attachXdgOutput(info *Info) {
	if m.closed || m.xdgOutputMgr.IsZero() || info == nil || !info.XdgOutput.IsZero() {
		return
	}
	xo, err := m.xdgOutputMgr.GetXdgOutput(info.Output)
	if err != nil {
		return
	}
	info.XdgOutput = xo
	xo.SetListener(xdg.OutputV1Listener{
		LogicalPosition: func(x, y int32) {
			info.LogicalX = int(x)
			info.LogicalY = int(y)
			info.HasLogical = true
		},
		LogicalSize: func(w, h int32) {
			info.LogicalW = int(w)
			info.LogicalH = int(h)
			info.HasLogical = true
		},
		Done: func() {
			// zxdg_output_v1 v1/v2 signal completion via xdg_output.done; v3+ deprecates
			// it in favor of wl_output.done.
			if xo.Version() < 3 && !m.closed && m.handler.OnDone != nil {
				m.handler.OnDone(info)
			}
		},
		Name: func(connector string) {
			if connector != "" {
				if info.Connector == "" {
					info.Connector = connector
				}
				if info.Label == "" {
					info.Label = connector
				}
			}
		},
		Description: func(desc string) {
			if desc != "" {
				info.Label = desc
			}
		},
	})
}

// ByID returns the tracked output Info for a wl_output object ID, or nil.
func (m *Manager) ByID(outputID uint32) *Info {
	return m.outputs[outputID]
}

// List returns all tracked outputs in deterministic order: origin (0,0) first,
// then left-to-right, top-to-bottom, and NameID.
func (m *Manager) List() []*Info {
	list := make([]*Info, 0, len(m.outputs))
	for _, o := range m.outputs {
		list = append(list, o)
	}
	slices.SortFunc(list, func(a, b *Info) int {
		ax, ay, _, _ := a.LogicalBounds()
		bx, by, _, _ := b.LogicalBounds()
		aOrigin := ax == 0 && ay == 0
		bOrigin := bx == 0 && by == 0
		if aOrigin != bOrigin {
			if aOrigin {
				return -1
			}
			return 1
		}
		return cmp.Or(
			cmp.Compare(ax, bx),
			cmp.Compare(ay, by),
			cmp.Compare(a.NameID, b.NameID),
		)
	})
	return list
}

// MaxScale returns the largest integer scale among the given wl_output IDs
// (or among all tracked outputs if ids is empty), defaulting to 1.
func (m *Manager) MaxScale(ids map[uint32]bool) int32 {
	best := int32(1)
	if len(ids) > 0 {
		for id := range ids {
			if o := m.outputs[id]; o != nil && o.Scale > best {
				best = o.Scale
			}
		}
		return best
	}
	for _, o := range m.outputs {
		if o.Scale > best {
			best = o.Scale
		}
	}
	return best
}

// MaxRefreshHz returns the highest refresh rate among the given wl_output IDs,
// falling back to all tracked outputs if none of ids report a refresh rate.
func (m *Manager) MaxRefreshHz(ids map[uint32]bool) float64 {
	best := 0.0
	for id := range ids {
		if o := m.outputs[id]; o != nil && o.RefreshHz > best {
			best = o.RefreshHz
		}
	}
	if best == 0 {
		for _, o := range m.outputs {
			if o.RefreshHz > best {
				best = o.RefreshHz
			}
		}
	}
	return best
}

// Close releases all tracked output proxies and prevents future global handling
// without closing the underlying transport.
func (m *Manager) Close() {
	if m == nil || m.closed {
		return
	}
	m.closed = true
	for id, info := range m.outputs {
		delete(m.outputs, id)
		releaseOutputInfo(info)
	}
	if !m.xdgOutputMgr.IsZero() {
		_ = m.xdgOutputMgr.Destroy()
		m.xdgOutputMgr = xdg.OutputManagerV1{}
	}
}
