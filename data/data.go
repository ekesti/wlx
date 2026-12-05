//go:build linux

// Package data unifies Wayland clipboard and drag-and-drop across
// ext_data_control_v1, zwlr_data_control_v1, and core wl_data_device,
// including pipe transfer, MIME offer lifecycle, and source cancellation.
package data

import (
	"errors"
	"io"
	"os"
	"slices"
	"time"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wlr"
	"github.com/ekesti/wlx/proto/wp"
	"golang.org/x/sys/unix"
)

const defaultReadTimeout = 2 * time.Second

// Offer represents a clipboard or drag-and-drop data offer from any of
// wl_data_offer, ext_data_control_offer_v1, or zwlr_data_control_offer_v1.
type Offer struct {
	conn          wlx.Transport
	id            uint32
	wl            core.DataOffer
	ext           wp.DataControlOfferV1
	wlr           wlr.DataControlOfferV1
	mimes         []string
	sourceActions uint32
	action        uint32
}

// ID returns the Wayland object ID of this offer.
func (o *Offer) ID() uint32 {
	if o == nil {
		return 0
	}
	return o.id
}

// MIMEs returns a copy of the MIME types advertised by this offer.
func (o *Offer) MIMEs() []string {
	if o == nil {
		return nil
	}
	return append([]string(nil), o.mimes...)
}

// HasMIME reports whether mime was advertised by this offer.
func (o *Offer) HasMIME(mime string) bool {
	return o != nil && slices.Contains(o.mimes, mime)
}

// SourceActions returns the last wl_data_offer.source_actions bitmask.
func (o *Offer) SourceActions() uint32 {
	if o == nil {
		return 0
	}
	return o.sourceActions
}

// Action returns the negotiated wl_data_offer.action bitmask.
func (o *Offer) Action() uint32 {
	if o == nil {
		return 0
	}
	return o.action
}

// StartReceive sends a Wayland receive request for mime over a Unix pipe,
// flushes the request, closes the write end, and returns the read end for
// synchronous or off-thread reading without blocking the dispatch goroutine.
func (o *Offer) StartReceive(mime string) (*os.File, error) {
	if o == nil || o.id == 0 {
		return nil, wlx.ErrUnsupported
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	var rerr error
	switch {
	case !o.ext.IsZero():
		rerr = o.ext.Receive(mime, int(w.Fd()))
	case !o.wlr.IsZero():
		rerr = o.wlr.Receive(mime, int(w.Fd()))
	case !o.wl.IsZero():
		rerr = o.wl.Receive(mime, int(w.Fd()))
	default:
		rerr = wlx.ErrUnsupported
	}
	if rerr != nil {
		_ = w.Close()
		_ = r.Close()
		return nil, rerr
	}
	if o.conn != nil {
		_ = o.conn.TryFlush()
	}
	_ = w.Close()
	return r, nil
}

// Read requests mime from the offer over a Unix pipe and reads until EOF or timeout.
// If timeout <= 0, a 2-second read deadline is used.
// Callers reading from their own process's clipboard source on the dispatch
// goroutine should either short-circuit locally or use StartReceive off-thread.
func (o *Offer) Read(mime string, timeout time.Duration) ([]byte, error) {
	r, err := o.StartReceive(mime)
	if err != nil {
		return nil, err
	}
	// Ensure the receive request actually reached the compositor before blocking
	// on the pipe read (StartReceive uses non-blocking TryFlush for async callers).
	if o.conn != nil {
		if err := o.conn.Flush(); err != nil {
			_ = r.Close()
			return nil, err
		}
	}
	if timeout <= 0 {
		timeout = defaultReadTimeout
	}
	_ = r.SetReadDeadline(time.Now().Add(timeout))
	payload, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		return nil, err
	}
	return payload, nil
}

// Accept responds to a wl_data_offer during drag-and-drop.
// Pass an empty mime string to reject the offer (sends NULL on the wire).
func (o *Offer) Accept(serial uint32, mime string) {
	if o == nil || o.wl.IsZero() {
		return
	}
	var opt *string
	if mime != "" {
		opt = &mime
	}
	_ = o.wl.Accept(serial, opt)
}

// SetActions sets the supported and preferred DnD actions on wl_data_offer v3+.
func (o *Offer) SetActions(actions, preferred uint32) {
	if o == nil || o.wl.IsZero() || o.wl.Version() < 3 {
		return
	}
	_ = o.wl.SetActions(actions, preferred)
}

// Finish sends wl_data_offer.finish if the offer is v3+ and has a negotiated action.
func (o *Offer) Finish() {
	if o == nil || o.wl.IsZero() || o.wl.Version() < 3 || o.action == 0 {
		return
	}
	_ = o.wl.Finish()
}

// Destroy destroys the underlying Wayland offer object.
func (o *Offer) Destroy() {
	if o == nil {
		return
	}
	if !o.ext.IsZero() {
		_ = o.ext.Destroy()
		o.ext = wp.DataControlOfferV1{}
	}
	if !o.wlr.IsZero() {
		_ = o.wlr.Destroy()
		o.wlr = wlr.DataControlOfferV1{}
	}
	if !o.wl.IsZero() {
		_ = o.wl.Destroy()
		o.wl = core.DataOffer{}
	}
	o.id = 0
}

// DragSourceHandler receives lifecycle events for an outgoing drag-and-drop source.
type DragSourceHandler struct {
	Action    func(dndAction uint32)
	Finished  func()
	Cancelled func()
}

// DragSource represents an active outgoing wl_data_source started via Device.StartDrag.
type DragSource struct {
	src core.DataSource
}

// Destroy destroys the underlying wl_data_source.
func (s *DragSource) Destroy() {
	if s == nil || s.src.IsZero() {
		return
	}
	_ = s.src.Destroy()
	s.src = core.DataSource{}
}

// Handler receives clipboard selection and incoming drag-and-drop callbacks.
// Every callback is optional.
//
// When DnDDrop is invoked, ownership of the dropped offer transfers to the
// handler (detached from hover tracking) so synchronous or asynchronous drop
// transfers and ask-action negotiation remain valid until the caller calls
// offer.Destroy().
type Handler struct {
	OnSelection func(offer *Offer)
	DnDEnter    func(serial uint32, surface core.Surface, x, y float64, offer *Offer)
	DnDMotion   func(time uint32, x, y float64)
	DnDLeave    func()
	DnDDrop     func(offer *Offer)
}

// Device manages clipboard selection (preferring ext_data_control_v1, then
// zwlr_data_control_v1, then core wl_data_device) and core wl_data_device DnD.
type Device struct {
	conn    wlx.Transport
	handler Handler
	seat    core.Seat
	closed  bool

	dataDeviceMgr core.DataDeviceManager
	dataDevice    core.DataDevice
	extMgr        wp.DataControlManagerV1
	extDev        wp.DataControlDeviceV1
	wlrMgr        wlr.DataControlManagerV1
	wlrDev        wlr.DataControlDeviceV1

	offers        map[uint32]*Offer
	selection     *Offer
	dndOffer      *Offer
	ownedWL       core.DataSource
	ownedExt      wp.DataControlSourceV1
	ownedWlr      wlr.DataControlSourceV1
	ownedData     map[string][]byte
	ownedOnCancel func()
}

// New creates a unified clipboard/DnD Device attached to conn.
func New(conn wlx.Transport, handler Handler) *Device {
	return &Device{
		conn:    conn,
		handler: handler,
		offers:  map[uint32]*Offer{},
	}
}

// HandleGlobal binds wl_data_device_manager, ext_data_control_manager_v1, and
// zwlr_data_control_manager_v1 from wl_registry.global.
// Returns true if the global was handled.
func (d *Device) HandleGlobal(reg core.Registry, name uint32, iface string, ver uint32) bool {
	if d.closed {
		return false
	}
	switch iface {
	case core.DataDeviceManagerInterface.Name:
		if !d.dataDeviceMgr.IsZero() {
			return true
		}
		obj, err := reg.Bind(name, &core.DataDeviceManagerInterface, wlx.ClampVersion(d.conn, &core.DataDeviceManagerInterface, ver, 3))
		if err != nil {
			return true
		}
		d.dataDeviceMgr = core.DataDeviceManagerFromObject(obj)
		d.initDataDevice()
		return true

	case wp.DataControlManagerV1Interface.Name:
		if !d.extMgr.IsZero() {
			return true
		}
		obj, err := reg.Bind(name, &wp.DataControlManagerV1Interface, 1)
		if err != nil {
			return true
		}
		d.extMgr = wp.DataControlManagerV1FromObject(obj)
		d.initDataControl()
		return true

	case wlr.DataControlManagerV1Interface.Name:
		if !d.extMgr.IsZero() || !d.wlrMgr.IsZero() {
			return true
		}
		obj, err := reg.Bind(name, &wlr.DataControlManagerV1Interface, wlx.ClampVersion(d.conn, &wlr.DataControlManagerV1Interface, ver, 2))
		if err != nil {
			return true
		}
		d.wlrMgr = wlr.DataControlManagerV1FromObject(obj)
		d.initDataControl()
		return true

	default:
		return false
	}
}

// BindSeat attaches a bound wl_seat and creates data devices for any already-bound managers.
func (d *Device) BindSeat(seat core.Seat) {
	if d.closed || seat.IsZero() {
		return
	}
	d.seat = seat
	d.initDataDevice()
	d.initDataControl()
}

// HasDataDevice reports whether core wl_data_device is active (required for DnD).
func (d *Device) HasDataDevice() bool { return d != nil && !d.dataDevice.IsZero() }

// HasDataControl reports whether ext_data_control_v1 or zwlr_data_control_v1 is active.
func (d *Device) HasDataControl() bool {
	return d != nil && (!d.extDev.IsZero() || !d.wlrDev.IsZero())
}

// Selection returns the current incoming clipboard Offer, or nil.
func (d *Device) Selection() *Offer {
	if d == nil {
		return nil
	}
	return d.selection
}

// OwnsSelection reports whether this Device currently owns an active clipboard source.
func (d *Device) OwnsSelection() bool {
	return d != nil && (!d.ownedExt.IsZero() || !d.ownedWlr.IsZero() || !d.ownedWL.IsZero())
}

// SetSelection takes clipboard ownership, advertising and asynchronously serving mimes.
// onCancelled is called when another client replaces the selection or ClearSelection/Close runs.
// If any Wayland request fails, the previous selection ownership is preserved intact.
func (d *Device) SetSelection(mimes map[string][]byte, serial uint32, onCancelled func()) error {
	if d == nil || d.closed {
		return wlx.ErrDestroyed
	}
	useExt := !d.extMgr.IsZero() && !d.extDev.IsZero()
	useWlr := !useExt && !d.wlrMgr.IsZero() && !d.wlrDev.IsZero()
	if !useExt && !useWlr && (d.dataDeviceMgr.IsZero() || d.dataDevice.IsZero()) {
		return wlx.ErrUnsupported
	}

	var prevCancel func()
	switch {
	case useExt:
		src, err := d.extMgr.CreateDataSource()
		if err != nil {
			return err
		}
		for m := range mimes {
			if err := src.Offer(m); err != nil {
				_ = src.Destroy()
				return err
			}
		}
		src.SetListener(wp.DataControlSourceV1Listener{
			Send: func(mime string, fd int) {
				serveFD(mimes[mime], fd)
			},
			Cancelled: func() {
				if d.ownedExt.ID() == src.ID() {
					d.releaseOwned()
				}
			},
		})
		if err := d.extDev.SetSelection(src); err != nil {
			_ = src.Destroy()
			return err
		}
		prevCancel = d.clearOwnedProxies()
		d.ownedExt = src

	case useWlr:
		src, err := d.wlrMgr.CreateDataSource()
		if err != nil {
			return err
		}
		for m := range mimes {
			if err := src.Offer(m); err != nil {
				_ = src.Destroy()
				return err
			}
		}
		src.SetListener(wlr.DataControlSourceV1Listener{
			Send: func(mime string, fd int) {
				serveFD(mimes[mime], fd)
			},
			Cancelled: func() {
				if d.ownedWlr.ID() == src.ID() {
					d.releaseOwned()
				}
			},
		})
		if err := d.wlrDev.SetSelection(src); err != nil {
			_ = src.Destroy()
			return err
		}
		prevCancel = d.clearOwnedProxies()
		d.ownedWlr = src

	default:
		src, err := d.dataDeviceMgr.CreateDataSource()
		if err != nil {
			return err
		}
		for m := range mimes {
			if err := src.Offer(m); err != nil {
				_ = src.Destroy()
				return err
			}
		}
		src.SetListener(core.DataSourceListener{
			Send: func(mime string, fd int) {
				serveFD(mimes[mime], fd)
			},
			Cancelled: func() {
				if d.ownedWL.ID() == src.ID() {
					d.releaseOwned()
				}
			},
		})
		if err := d.dataDevice.SetSelection(src, serial); err != nil {
			_ = src.Destroy()
			return err
		}
		prevCancel = d.clearOwnedProxies()
		d.ownedWL = src
	}

	// Install new ownership before invoking the previous owner's cancellation
	// callback so a reentrant SetSelection inside prevCancel supersedes cleanly.
	d.ownedData = mimes
	d.ownedOnCancel = onCancelled
	if d.conn != nil {
		_ = d.conn.TryFlush()
	}
	if prevCancel != nil {
		prevCancel()
	}
	return nil
}

// ClearSelection releases any owned clipboard source and clears the selection.
func (d *Device) ClearSelection(serial uint32) {
	if d == nil || d.closed {
		return
	}
	d.releaseOwned()
	if d.selection != nil {
		delete(d.offers, d.selection.id)
		d.selection.Destroy()
		d.selection = nil
	}
	switch {
	case !d.extDev.IsZero():
		_ = d.extDev.SetSelection(wp.DataControlSourceV1{})
	case !d.wlrDev.IsZero():
		_ = d.wlrDev.SetSelection(wlr.DataControlSourceV1{})
	case !d.dataDevice.IsZero():
		_ = d.dataDevice.SetSelection(core.DataSource{}, serial)
	default:
		return
	}
	if d.conn != nil {
		_ = d.conn.TryFlush()
	}
}

// StartDrag creates a wl_data_source serving mimes and initiates wl_data_device.start_drag.
// The caller retains ownership of the returned DragSource and should call Destroy when finished.
func (d *Device) StartDrag(origin, icon core.Surface, mimes map[string][]byte, actions, serial uint32, h DragSourceHandler) (*DragSource, error) {
	if d == nil || d.closed || origin.IsZero() || d.dataDeviceMgr.IsZero() || d.dataDevice.IsZero() {
		return nil, wlx.ErrUnsupported
	}
	src, err := d.dataDeviceMgr.CreateDataSource()
	if err != nil {
		return nil, err
	}
	for m := range mimes {
		if err := src.Offer(m); err != nil {
			_ = src.Destroy()
			return nil, err
		}
	}
	if src.Version() >= 3 && actions != 0 {
		if err := src.SetActions(actions); err != nil {
			_ = src.Destroy()
			return nil, err
		}
	}
	src.SetListener(core.DataSourceListener{
		Send: func(mime string, fd int) {
			serveFD(mimes[mime], fd)
		},
		Cancelled: func() {
			if h.Cancelled != nil {
				h.Cancelled()
			}
		},
		DndFinished: func() {
			if h.Finished != nil {
				h.Finished()
			}
		},
		Action: func(action uint32) {
			if h.Action != nil {
				h.Action(action)
			}
		},
	})
	if err := d.dataDevice.StartDrag(src, origin, icon, serial); err != nil {
		_ = src.Destroy()
		return nil, err
	}
	return &DragSource{src: src}, nil
}

// ReleaseDnDOffer destroys the currently tracked incoming hover DnD offer (if it
// is not also the active clipboard selection) and clears hover DnD offer state.
func (d *Device) ReleaseDnDOffer() {
	if d == nil || d.dndOffer == nil {
		return
	}
	if d.selection == nil || d.selection.id != d.dndOffer.id {
		delete(d.offers, d.dndOffer.id)
		d.dndOffer.Destroy()
	}
	d.dndOffer = nil
}

// Close destroys all tracked offers, owned clipboard sources, and bound data
// device proxies, stopping further event delivery.
func (d *Device) Close() {
	if d == nil || d.closed {
		return
	}
	d.closed = true
	d.ReleaseDnDOffer()
	d.selection = nil
	for id, off := range d.offers {
		delete(d.offers, id)
		off.Destroy()
	}
	d.releaseOwned()
	if !d.extDev.IsZero() {
		_ = d.extDev.Destroy()
		d.extDev = wp.DataControlDeviceV1{}
	}
	if !d.wlrDev.IsZero() {
		_ = d.wlrDev.Destroy()
		d.wlrDev = wlr.DataControlDeviceV1{}
	}
	if !d.dataDevice.IsZero() {
		if d.dataDevice.Version() >= 2 {
			_ = d.dataDevice.Release()
		} else {
			d.dataDevice.DestroyProxy()
		}
		d.dataDevice = core.DataDevice{}
	}
	if !d.extMgr.IsZero() {
		_ = d.extMgr.Destroy()
		d.extMgr = wp.DataControlManagerV1{}
	}
	if !d.wlrMgr.IsZero() {
		_ = d.wlrMgr.Destroy()
		d.wlrMgr = wlr.DataControlManagerV1{}
	}
	d.dataDeviceMgr = core.DataDeviceManager{}
}

func (d *Device) clearOwnedProxies() func() {
	if !d.ownedExt.IsZero() {
		_ = d.ownedExt.Destroy()
		d.ownedExt = wp.DataControlSourceV1{}
	}
	if !d.ownedWlr.IsZero() {
		_ = d.ownedWlr.Destroy()
		d.ownedWlr = wlr.DataControlSourceV1{}
	}
	if !d.ownedWL.IsZero() {
		_ = d.ownedWL.Destroy()
		d.ownedWL = core.DataSource{}
	}
	d.ownedData = nil
	fn := d.ownedOnCancel
	d.ownedOnCancel = nil
	return fn
}

func (d *Device) releaseOwned() {
	if fn := d.clearOwnedProxies(); fn != nil {
		fn()
	}
}

func (d *Device) initDataDevice() {
	if d.closed || d.dataDeviceMgr.IsZero() || d.seat.IsZero() || !d.dataDevice.IsZero() {
		return
	}
	dev, err := d.dataDeviceMgr.GetDataDevice(d.seat)
	if err != nil {
		return
	}
	d.dataDevice = dev
	dev.SetListener(core.DataDeviceListener{
		DataOffer: d.registerWLOffer,
		Enter: func(serial uint32, surf core.Surface, x, y wlx.Fixed, offer core.DataOffer) {
			if d.closed {
				return
			}
			d.ReleaseDnDOffer()
			d.dndOffer = d.offers[offer.ID()]
			if d.handler.DnDEnter != nil {
				d.handler.DnDEnter(serial, surf, x.Float64(), y.Float64(), d.dndOffer)
			}
		},
		Leave: func() {
			if d.closed {
				return
			}
			if d.handler.DnDLeave != nil {
				d.handler.DnDLeave()
			}
			d.ReleaseDnDOffer()
		},
		Motion: func(ms uint32, x, y wlx.Fixed) {
			if d.closed {
				return
			}
			if d.handler.DnDMotion != nil {
				d.handler.DnDMotion(ms, x.Float64(), y.Float64())
			}
		},
		Drop: func() {
			if d.closed {
				return
			}
			off := d.dndOffer
			d.dndOffer = nil
			if off != nil && (d.selection == nil || d.selection.id != off.id) {
				delete(d.offers, off.id)
			}
			if d.handler.DnDDrop != nil {
				d.handler.DnDDrop(off)
			} else if off != nil {
				off.Destroy()
			}
		},
		Selection: func(offer core.DataOffer) {
			if d.closed {
				return
			}
			id := offer.ID()
			if d.HasDataControl() {
				// Prefer data-control device for selection tracking (works unfocused),
				// but still destroy the unused wl_data_offer so it does not leak proxies.
				d.dropOffer(id)
				return
			}
			d.setSelection(id)
		},
	})
}

func (d *Device) initDataControl() {
	if d.closed || d.seat.IsZero() {
		return
	}
	if !d.extMgr.IsZero() {
		if !d.extDev.IsZero() {
			return
		}
		// Upgrade from zwlr_data_control_v1 if it was bound before ext arrived.
		if !d.wlrDev.IsZero() {
			if !d.ownedWlr.IsZero() {
				return
			}
			_ = d.wlrDev.Destroy()
			d.wlrDev = wlr.DataControlDeviceV1{}
		}
		dev, err := d.extMgr.GetDataDevice(d.seat)
		if err != nil {
			return
		}
		d.extDev = dev
		dev.SetListener(wp.DataControlDeviceV1Listener{
			DataOffer: d.registerExtOffer,
			Selection: func(offer wp.DataControlOfferV1) {
				if !d.closed {
					d.setSelection(offer.ID())
				}
			},
			Finished: func() {
				_ = d.extDev.Destroy()
				d.extDev = wp.DataControlDeviceV1{}
			},
			PrimarySelection: func(offer wp.DataControlOfferV1) {
				d.dropOffer(offer.ID())
			},
		})
		return
	}
	if !d.wlrMgr.IsZero() && d.wlrDev.IsZero() {
		dev, err := d.wlrMgr.GetDataDevice(d.seat)
		if err != nil {
			return
		}
		d.wlrDev = dev
		dev.SetListener(wlr.DataControlDeviceV1Listener{
			DataOffer: d.registerWlrOffer,
			Selection: func(offer wlr.DataControlOfferV1) {
				if !d.closed {
					d.setSelection(offer.ID())
				}
			},
			Finished: func() {
				_ = d.wlrDev.Destroy()
				d.wlrDev = wlr.DataControlDeviceV1{}
			},
			PrimarySelection: func(offer wlr.DataControlOfferV1) {
				d.dropOffer(offer.ID())
			},
		})
	}
}

func (d *Device) registerWLOffer(o core.DataOffer) {
	if d.closed || o.IsZero() {
		return
	}
	off := &Offer{conn: d.conn, id: o.ID(), wl: o}
	d.offers[off.id] = off
	o.SetListener(core.DataOfferListener{
		Offer:         func(mime string) { off.mimes = append(off.mimes, mime) },
		SourceActions: func(actions uint32) { off.sourceActions = actions },
		Action:        func(action uint32) { off.action = action },
	})
}

func (d *Device) registerExtOffer(o wp.DataControlOfferV1) {
	if d.closed || o.IsZero() {
		return
	}
	off := &Offer{conn: d.conn, id: o.ID(), ext: o}
	d.offers[off.id] = off
	o.SetListener(wp.DataControlOfferV1Listener{
		Offer: func(mime string) { off.mimes = append(off.mimes, mime) },
	})
}

func (d *Device) registerWlrOffer(o wlr.DataControlOfferV1) {
	if d.closed || o.IsZero() {
		return
	}
	off := &Offer{conn: d.conn, id: o.ID(), wlr: o}
	d.offers[off.id] = off
	o.SetListener(wlr.DataControlOfferV1Listener{
		Offer: func(mime string) { off.mimes = append(off.mimes, mime) },
	})
}

func (d *Device) setSelection(id uint32) {
	if d.selection != nil && d.selection.id != id {
		delete(d.offers, d.selection.id)
		d.selection.Destroy()
	}
	if id == 0 {
		d.selection = nil
	} else {
		d.selection = d.offers[id]
	}
	if d.handler.OnSelection != nil {
		d.handler.OnSelection(d.selection)
	}
}

func (d *Device) dropOffer(id uint32) {
	if id == 0 {
		return
	}
	off := d.offers[id]
	if off == nil || off == d.selection || off == d.dndOffer {
		return
	}
	delete(d.offers, id)
	off.Destroy()
}

func writeAllFD(fd int, payload []byte) {
	_ = unix.SetNonblock(fd, true)
	for len(payload) > 0 {
		n, err := unix.Write(fd, payload)
		if n > 0 {
			payload = payload[n:]
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
			ready, perr := unix.Poll(pfd, 2000)
			if errors.Is(perr, unix.EINTR) {
				continue
			}
			if perr != nil || ready <= 0 || pfd[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				break
			}
			continue
		}
		if err != nil || n == 0 {
			break
		}
	}
}

func serveFD(payload []byte, fd int) {
	go func() {
		writeAllFD(fd, payload)
		_ = unix.Close(fd)
	}()
}
