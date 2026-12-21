//go:build linux

// Package globals binds standard desktop Wayland registry globals with automatic
// version clamping, xdg_wm_base ping/pong replies, and pluggable manager delegation.
package globals

import (
	"fmt"
	"slices"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wlr"
	"ekesti.dev/wlx/proto/wp"
	"ekesti.dev/wlx/proto/xdg"
)

// Handler claims matching wl_registry.global advertisements before Globals binds defaults.
// Packages such as output.Manager, seat.Manager, data.Device, and ime.Client implement Handler.
type Handler interface {
	HandleGlobal(reg core.Registry, name uint32, iface string, version uint32) bool
}

// RemoveHandler optionally receives wl_registry.global_remove notifications.
type RemoveHandler interface {
	HandleGlobalRemove(name uint32)
}

// Globals holds the bound Wayland registry and standard desktop compositor globals.
type Globals struct {
	conn     wlx.Transport
	handlers []Handler
	removers []RemoveHandler

	Registry           core.Registry
	Compositor         core.Compositor
	Subcompositor      core.Subcompositor
	Shm                core.Shm
	XdgWmBase          xdg.WmBase
	DecorationMgr      xdg.DecorationManagerV1
	FractionalScaleMgr wp.FractionalScaleManagerV1
	Viewporter         wp.Viewporter
	Activation         xdg.ActivationV1
	ExporterV2         xdg.ExporterV2
	LayerShell         wlr.LayerShellV1
}

// Bind creates a wl_registry listener, delegates advertisements to handlers first,
// binds standard desktop globals (automatically answering xdg_wm_base.ping), and
// runs two roundtrips so bound globals and secondary state (seat capabilities,
// output geometry, data devices) are populated before returning.
func Bind(conn wlx.Transport, handlers ...Handler) (*Globals, error) {
	if conn == nil {
		return nil, fmt.Errorf("wlx/globals: nil transport")
	}
	disp := core.DisplayFromObject(conn.Display())
	reg, err := disp.GetRegistry()
	if err != nil {
		return nil, fmt.Errorf("wlx/globals: get_registry: %w", err)
	}
	g := &Globals{
		conn:     conn,
		Registry: reg,
	}
	for _, h := range handlers {
		if h == nil {
			continue
		}
		g.handlers = append(g.handlers, h)
		if rh, ok := h.(RemoveHandler); ok {
			g.removers = append(g.removers, rh)
		}
	}
	type advertisedGlobal struct {
		name  uint32
		iface string
		ver   uint32
	}
	var initial []advertisedGlobal
	reg.SetListener(core.RegistryListener{
		Global: func(name uint32, iface string, ver uint32) {
			initial = append(initial, advertisedGlobal{name: name, iface: iface, ver: ver})
		},
		GlobalRemove: func(name uint32) {
			initial = slices.DeleteFunc(initial, func(ag advertisedGlobal) bool { return ag.name == name })
		},
	})
	if err := conn.Roundtrip(); err != nil {
		return nil, fmt.Errorf("wlx/globals: initial roundtrip: %w", err)
	}

	reg.SetListener(core.RegistryListener{
		Global: g.handleGlobal,
		GlobalRemove: func(name uint32) {
			for _, rh := range g.removers {
				rh.HandleGlobalRemove(name)
			}
		},
	})
	// Dispatch manager globals before wl_seat so seat-dependent handlers (such as
	// data.Device choosing ext_data_control_v1 over zwlr_data_control_v1) see all
	// advertised managers before creating seat devices.
	for _, ag := range initial {
		if ag.iface != core.SeatInterface.Name {
			g.handleGlobal(ag.name, ag.iface, ag.ver)
		}
	}
	for _, ag := range initial {
		if ag.iface == core.SeatInterface.Name {
			g.handleGlobal(ag.name, ag.iface, ag.ver)
		}
	}
	if err := conn.Roundtrip(); err != nil {
		return nil, fmt.Errorf("wlx/globals: initial roundtrip: %w", err)
	}
	return g, nil
}

func (g *Globals) handleGlobal(name uint32, iface string, ver uint32) {
	for _, h := range g.handlers {
		if h.HandleGlobal(g.Registry, name, iface, ver) {
			return
		}
	}
	switch iface {
	case core.CompositorInterface.Name:
		if g.Compositor.IsZero() {
			if obj, err := g.Registry.Bind(name, &core.CompositorInterface, wlx.ClampVersion(g.conn, &core.CompositorInterface, ver, 6)); err == nil {
				g.Compositor = core.CompositorFromObject(obj)
			}
		}
	case core.SubcompositorInterface.Name:
		if g.Subcompositor.IsZero() {
			if obj, err := g.Registry.Bind(name, &core.SubcompositorInterface, 1); err == nil {
				g.Subcompositor = core.SubcompositorFromObject(obj)
			}
		}
	case core.ShmInterface.Name:
		if g.Shm.IsZero() {
			if obj, err := g.Registry.Bind(name, &core.ShmInterface, 1); err == nil {
				g.Shm = core.ShmFromObject(obj)
			}
		}
	case xdg.WmBaseInterface.Name:
		if g.XdgWmBase.IsZero() {
			if obj, err := g.Registry.Bind(name, &xdg.WmBaseInterface, wlx.ClampVersion(g.conn, &xdg.WmBaseInterface, ver, 6)); err == nil {
				g.XdgWmBase = xdg.WmBaseFromObject(obj)
				g.XdgWmBase.SetListener(xdg.WmBaseListener{
					Ping: func(serial uint32) {
						_ = g.XdgWmBase.Pong(serial)
						_ = g.conn.TryFlush()
					},
				})
			}
		}
	case xdg.DecorationManagerV1Interface.Name:
		if g.DecorationMgr.IsZero() {
			if obj, err := g.Registry.Bind(name, &xdg.DecorationManagerV1Interface, 1); err == nil {
				g.DecorationMgr = xdg.DecorationManagerV1FromObject(obj)
			}
		}
	case wp.FractionalScaleManagerV1Interface.Name:
		if g.FractionalScaleMgr.IsZero() {
			if obj, err := g.Registry.Bind(name, &wp.FractionalScaleManagerV1Interface, 1); err == nil {
				g.FractionalScaleMgr = wp.FractionalScaleManagerV1FromObject(obj)
			}
		}
	case wp.ViewporterInterface.Name:
		if g.Viewporter.IsZero() {
			if obj, err := g.Registry.Bind(name, &wp.ViewporterInterface, 1); err == nil {
				g.Viewporter = wp.ViewporterFromObject(obj)
			}
		}
	case xdg.ActivationV1Interface.Name:
		if g.Activation.IsZero() {
			if obj, err := g.Registry.Bind(name, &xdg.ActivationV1Interface, 1); err == nil {
				g.Activation = xdg.ActivationV1FromObject(obj)
			}
		}
	case xdg.ExporterV2Interface.Name:
		if g.ExporterV2.IsZero() {
			if obj, err := g.Registry.Bind(name, &xdg.ExporterV2Interface, 1); err == nil {
				g.ExporterV2 = xdg.ExporterV2FromObject(obj)
			}
		}
	case wlr.LayerShellV1Interface.Name:
		if g.LayerShell.IsZero() {
			if obj, err := g.Registry.Bind(name, &wlr.LayerShellV1Interface, wlx.ClampVersion(g.conn, &wlr.LayerShellV1Interface, ver, 4)); err == nil {
				g.LayerShell = wlr.LayerShellV1FromObject(obj)
			}
		}
	}
}
