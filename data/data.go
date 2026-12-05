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

// Read requests mime from the offer over a Unix pipe and reads until EOF or timeout.
// If timeout <= 0, a 2-second read deadline is used.
func (o *Offer) Read(mime string, timeout time.Duration) ([]byte, error) {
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
		_ = o.conn.Flush()
	}
	_ = w.Close()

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
type Handler struct {
	OnSelection func(offer *Offer)
	DnDEnter    func(serial uint32, surface core.Surface, x, y float64, offer *Offer)
	DnDMotion   func(time uint32, x, y float64)
	DnDLeave    func()
	DnDDrop     func()
}

// Device manages clipboard selection (preferring ext_data_control_v1, then
// zwlr_data_control_v1, then core wl_data_device) and core wl_data_device DnD.
type Device struct {
	conn    wlx.Transport
	handler Handler
	seat    core.Seat

	dataDeviceMgr core.DataDeviceManager
	dataDevice    core.DataDevice
	extMgr        wp.DataControlManagerV1
	extDev        wp.DataControlDeviceV1
	wlrMgr        wlr.DataControlManagerV1
	wlrDev        wlr.DataControlDeviceV1

	offers       map[uint32]*Offer
	selection    *Offer
	dndOffer     *Offer
	ownedWL      core.DataSource
	ownedExt     wp.DataControlSourceV1
	ownedWlr     wlr.DataControlSourceV1
	ownedData    map[string][]byte
	ownedOnCanel func()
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
		if !d.extMgr.IsZero() || !d.wlrMgr.IsZero() {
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
	if seat.IsZero() {
		return
	}
	d.seat = seat
	d.initDataDevice()
	d.initDataControl()
}

// HasDataDevice reports whether core wl_data_device is active (required for DnD).
func (d *Device) HasDataDevice() bool { return !d.dataDevice.IsZero() }

// HasDataControl reports whether ext_data_control_v1 or zwlr_data_control_v1 is active.
func (d *Device) HasDataControl() bool { return !d.extDev.IsZero() || !d.wlrDev.IsZero() }

// Selection returns the current incoming clipboard Offer, or nil.
func (d *Device) Selection() *Offer { return d.selection }

// OwnsSelection reports whether this Device currently owns an active clipboard source.
func (d *Device) OwnsSelection() bool {
	return !d.ownedExt.IsZero() || !d.ownedWlr.IsZero() || !d.ownedWL.IsZero()
}

// SetSelection takes clipboard ownership, advertising and asynchronously serving mimes.
// onCancelled is called when another client replaces the selection or ClearSelection/Close runs.
func (d *Device) SetSelection(mimes map[string][]byte, serial uint32, onCancelled func()) error {
	useExt := !d.extMgr.IsZero() && !d.extDev.IsZero()
	useWlr := !useExt && !d.wlrMgr.IsZero() && !d.wlrDev.IsZero()
	if !useExt && !useWlr && (d.dataDeviceMgr.IsZero() || d.dataDevice.IsZero()) {
		return wlx.ErrUnsupported
	}

	d.releaseOwned()
	d.ownedData = mimes
	d.ownedOnCanel = onCancelled

	switch {
	case useExt:
		src, err := d.extMgr.CreateDataSource()
		if err != nil {
			d.ownedData = nil
			d.ownedOnCanel = nil
			return err
		}
		d.ownedExt = src
		for m := range mimes {
			_ = src.Offer(m)
		}
		src.SetListener(wp.DataControlSourceV1Listener{
			Send: func(mime string, fd int) {
				serveFD(d.ownedData[mime], fd)
			},
			Cancelled: func() {
				if d.ownedExt.ID() == src.ID() {
					d.releaseOwned()
				}
			},
		})
		_ = d.extDev.SetSelection(src)

	case useWlr:
		src, err := d.wlrMgr.CreateDataSource()
		if err != nil {
			d.ownedData = nil
			d.ownedOnCanel = nil
			return err
		}
		d.ownedWlr = src
		for m := range mimes {
			_ = src.Offer(m)
		}
		src.SetListener(wlr.DataControlSourceV1Listener{
			Send: func(mime string, fd int) {
				serveFD(d.ownedData[mime], fd)
			},
			Cancelled: func() {
				if d.ownedWlr.ID() == src.ID() {
					d.releaseOwned()
				}
			},
		})
		_ = d.wlrDev.SetSelection(src)

	default:
		src, err := d.dataDeviceMgr.CreateDataSource()
		if err != nil {
			d.ownedData = nil
			d.ownedOnCanel = nil
			return err
		}
		d.ownedWL = src
		for m := range mimes {
			_ = src.Offer(m)
		}
		src.SetListener(core.DataSourceListener{
			Send: func(mime string, fd int) {
				serveFD(d.ownedData[mime], fd)
			},
			Cancelled: func() {
				if d.ownedWL.ID() == src.ID() {
					d.releaseOwned()
				}
			},
		})
		_ = d.dataDevice.SetSelection(src, serial)
	}

	if d.conn != nil {
		_ = d.conn.Flush()
	}
	return nil
}

// ClearSelection releases any owned clipboard source and clears the selection.
func (d *Device) ClearSelection(serial uint32) {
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
		_ = d.conn.Flush()
	}
}

// StartDrag creates a wl_data_source serving mimes and initiates wl_data_device.start_drag.
// The caller retains ownership of the returned DragSource and should call Destroy when finished.
func (d *Device) StartDrag(origin, icon core.Surface, mimes map[string][]byte, actions, serial uint32, h DragSourceHandler) (*DragSource, error) {
	if origin.IsZero() || d.dataDeviceMgr.IsZero() || d.dataDevice.IsZero() {
		return nil, wlx.ErrUnsupported
	}
	src, err := d.dataDeviceMgr.CreateDataSource()
	if err != nil {
		return nil, err
	}
	for m := range mimes {
		_ = src.Offer(m)
	}
	if src.Version() >= 3 && actions != 0 {
		_ = src.SetActions(actions)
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

// ReleaseDnDOffer destroys the currently tracked incoming DnD offer (if it is not
// also the active clipboard selection) and clears DnD offer state.
func (d *Device) ReleaseDnDOffer() {
	if d.dndOffer == nil {
		return
	}
	if d.selection == nil || d.selection.id != d.dndOffer.id {
		delete(d.offers, d.dndOffer.id)
		d.dndOffer.Destroy()
	}
	d.dndOffer = nil
}

// Close destroys all tracked offers and any owned clipboard source.
func (d *Device) Close() {
	d.ReleaseDnDOffer()
	d.selection = nil
	for id, off := range d.offers {
		delete(d.offers, id)
		off.Destroy()
	}
	d.releaseOwned()
}

func (d *Device) releaseOwned() {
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
	if fn := d.ownedOnCanel; fn != nil {
		d.ownedOnCanel = nil
		fn()
	}
}

func (d *Device) initDataDevice() {
	if d.dataDeviceMgr.IsZero() || d.seat.IsZero() || !d.dataDevice.IsZero() {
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
			d.ReleaseDnDOffer()
			d.dndOffer = d.offers[offer.ID()]
			if d.handler.DnDEnter != nil {
				d.handler.DnDEnter(serial, surf, x.Float64(), y.Float64(), d.dndOffer)
			}
		},
		Leave: func() {
			if d.handler.DnDLeave != nil {
				d.handler.DnDLeave()
			}
			d.ReleaseDnDOffer()
		},
		Motion: func(ms uint32, x, y wlx.Fixed) {
			if d.handler.DnDMotion != nil {
				d.handler.DnDMotion(ms, x.Float64(), y.Float64())
			}
		},
		Drop: func() {
			if d.handler.DnDDrop != nil {
				d.handler.DnDDrop()
			}
			d.ReleaseDnDOffer()
		},
		Selection: func(offer core.DataOffer) {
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
	if d.seat.IsZero() || d.HasDataControl() {
		return
	}
	if !d.extMgr.IsZero() {
		dev, err := d.extMgr.GetDataDevice(d.seat)
		if err != nil {
			return
		}
		d.extDev = dev
		dev.SetListener(wp.DataControlDeviceV1Listener{
			DataOffer: d.registerExtOffer,
			Selection: func(offer wp.DataControlOfferV1) {
				d.setSelection(offer.ID())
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
	if !d.wlrMgr.IsZero() {
		dev, err := d.wlrMgr.GetDataDevice(d.seat)
		if err != nil {
			return
		}
		d.wlrDev = dev
		dev.SetListener(wlr.DataControlDeviceV1Listener{
			DataOffer: d.registerWlrOffer,
			Selection: func(offer wlr.DataControlOfferV1) {
				d.setSelection(offer.ID())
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
	if o.IsZero() {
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
	if o.IsZero() {
		return
	}
	off := &Offer{conn: d.conn, id: o.ID(), ext: o}
	d.offers[off.id] = off
	o.SetListener(wp.DataControlOfferV1Listener{
		Offer: func(mime string) { off.mimes = append(off.mimes, mime) },
	})
}

func (d *Device) registerWlrOffer(o wlr.DataControlOfferV1) {
	if o.IsZero() {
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

// WriteAllFD writes payload to fd, handling EINTR and non-blocking EAGAIN via POLLOUT
// with a 2-second write stall timeout so large clipboard payloads (>64KB pipe buffer)
// transfer cleanly without truncating or blocking forever on a dead reader.
func WriteAllFD(fd int, payload []byte) {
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
		WriteAllFD(fd, payload)
		_ = unix.Close(fd)
	}()
}
