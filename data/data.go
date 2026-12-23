//go:build linux

// Package data unifies Wayland clipboard and drag-and-drop across
// ext_data_control_v1, zwlr_data_control_v1, and core wl_data_device,
// including pipe transfer, MIME offer lifecycle, and source cancellation.
package data

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"time"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/wlr"
	"ekesti.dev/wlx/proto/wp"
	"golang.org/x/sys/unix"
)

const (
	defaultReadTimeout       = 2 * time.Second
	defaultMaxReadBytes      = int64(64 << 20)
	maxConcurrentSendWorkers = 32
	defaultSendTotalTimeout  = 15 * time.Second
	defaultSendStallTimeout  = 2 * time.Second
)

// ErrOfferTooLarge is returned by Offer.Read and Offer.ReadLimited when an offer
// sends more data than the configured byte limit.
var ErrOfferTooLarge = errors.New("wlx/data: offer payload exceeds limit")

type offerOrigin uint8

const (
	offerOriginCore offerOrigin = iota + 1
	offerOriginExt
	offerOriginWlr
)

type rawOffer interface {
	ID() uint32
	Receive(mime string, fd int) error
	Destroy() error
}

type selectionSource interface {
	ID() uint32
	Offer(mime string) error
	Destroy() error
}

// Offer represents a clipboard or drag-and-drop data offer from any of
// wl_data_offer, ext_data_control_offer_v1, or zwlr_data_control_offer_v1.
type Offer struct {
	conn          wlx.Transport
	id            uint32
	raw           rawOffer
	wl            core.DataOffer // non-zero only for core wl_data_offer (DnD actions)
	origin        offerOrigin
	devID         uint32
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
	if o == nil || o.raw == nil || o.id == 0 {
		return nil, wlx.ErrUnsupported
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if err := o.raw.Receive(mime, int(w.Fd())); err != nil {
		_ = w.Close()
		_ = r.Close()
		return nil, err
	}
	if o.conn != nil {
		_ = o.conn.TryFlush()
	}
	_ = w.Close()
	return r, nil
}

// Read requests mime from the offer over a Unix pipe and reads until EOF, timeout,
// or the default 64 MiB safety limit. If timeout <= 0, a 2-second deadline is used.
// Callers reading from their own process's clipboard source on the dispatch
// goroutine should either short-circuit locally or use StartReceive off-thread.
func (o *Offer) Read(mime string, timeout time.Duration) ([]byte, error) {
	return o.ReadLimited(mime, timeout, defaultMaxReadBytes)
}

// ReadLimited requests mime from the offer over a Unix pipe and reads until EOF,
// timeout, or maxBytes. If timeout <= 0, a 2-second deadline is used (bounding
// both outbound socket flush and pipe reads). If maxBytes <= 0, a 64 MiB limit
// is used. Returns ErrOfferTooLarge if the sender writes more than maxBytes.
func (o *Offer) ReadLimited(mime string, timeout time.Duration, maxBytes int64) ([]byte, error) {
	if o == nil || o.raw == nil || o.id == 0 {
		return nil, wlx.ErrUnsupported
	}
	if timeout <= 0 {
		timeout = defaultReadTimeout
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxReadBytes
	}
	deadline := time.Now().Add(timeout)
	r, err := o.StartReceive(mime)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	// Ensure the receive request actually reached the compositor within deadline
	// without blocking past timeout on a full Wayland socket.
	if err := flushUntil(o.conn, deadline); err != nil {
		return nil, err
	}
	if !time.Now().Before(deadline) {
		return nil, os.ErrDeadlineExceeded
	}
	_ = r.SetReadDeadline(deadline)
	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++
	}
	payload, err := io.ReadAll(io.LimitReader(r, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(payload)) > maxBytes {
		return nil, ErrOfferTooLarge
	}
	return payload, nil
}

func flushUntil(conn wlx.Transport, deadline time.Time) error {
	if conn == nil {
		return nil
	}
	for {
		err := conn.TryFlush()
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return os.ErrDeadlineExceeded
		}
		fd := conn.DisplayFD()
		if fd < 0 {
			return err
		}
		ms := int(rem.Milliseconds())
		if ms <= 0 {
			ms = 1
		}
		pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		ready, perr := unix.Poll(pfd, ms)
		if errors.Is(perr, unix.EINTR) {
			continue
		}
		if perr != nil {
			return perr
		}
		if ready == 0 {
			return os.ErrDeadlineExceeded
		}
	}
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
	if o.raw != nil {
		_ = o.raw.Destroy()
		o.raw = nil
	}
	o.wl = core.DataOffer{}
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

	dataDeviceMgr     core.DataDeviceManager
	dataDeviceMgrName uint32
	hasDataDeviceMgr  bool
	dataDevice        core.DataDevice
	extMgr            wp.DataControlManagerV1
	extMgrName        uint32
	hasExtMgr         bool
	extDev            wp.DataControlDeviceV1
	wlrMgr            wlr.DataControlManagerV1
	wlrMgrName        uint32
	hasWlrMgr         bool
	wlrDev            wlr.DataControlDeviceV1

	offers        map[uint32]*Offer
	selection     *Offer
	dndOffer      *Offer
	ownedSrc      selectionSource
	ownedOrigin   offerOrigin
	ownedDevID    uint32
	ownedOnCancel func()

	sendSem          chan struct{}
	sendTotalTimeout time.Duration
	sendStallTimeout time.Duration
}

var fallbackSendSem = make(chan struct{}, maxConcurrentSendWorkers)

// New creates a unified clipboard/DnD Device attached to conn.
func New(conn wlx.Transport, handler Handler) *Device {
	return &Device{
		conn:             conn,
		handler:          handler,
		offers:           map[uint32]*Offer{},
		sendSem:          make(chan struct{}, maxConcurrentSendWorkers),
		sendTotalTimeout: defaultSendTotalTimeout,
		sendStallTimeout: defaultSendStallTimeout,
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
		if obj, err := reg.Bind(name, &core.DataDeviceManagerInterface, wlx.ClampVersion(d.conn, &core.DataDeviceManagerInterface, ver, 3)); err == nil {
			d.dataDeviceMgr = core.DataDeviceManagerFromObject(obj)
			d.dataDeviceMgrName = name
			d.hasDataDeviceMgr = true
			d.initDataDevice()
		}
		return true

	case wp.DataControlManagerV1Interface.Name:
		if !d.extMgr.IsZero() {
			return true
		}
		if obj, err := reg.Bind(name, &wp.DataControlManagerV1Interface, 1); err == nil {
			d.extMgr = wp.DataControlManagerV1FromObject(obj)
			d.extMgrName = name
			d.hasExtMgr = true
			d.initDataControl()
		}
		return true

	case wlr.DataControlManagerV1Interface.Name:
		if !d.extMgr.IsZero() || !d.wlrMgr.IsZero() {
			return true
		}
		if obj, err := reg.Bind(name, &wlr.DataControlManagerV1Interface, wlx.ClampVersion(d.conn, &wlr.DataControlManagerV1Interface, ver, 2)); err == nil {
			d.wlrMgr = wlr.DataControlManagerV1FromObject(obj)
			d.wlrMgrName = name
			d.hasWlrMgr = true
			d.initDataControl()
		}
		return true

	default:
		return false
	}
}

// HandleGlobalRemove retires any bound data manager global matching registry name
// so a replacement advertisement can rebind cleanly.
func (d *Device) HandleGlobalRemove(name uint32) {
	if d == nil || d.closed {
		return
	}
	switch {
	case !d.dataDeviceMgr.IsZero() && d.hasDataDeviceMgr && d.dataDeviceMgrName == name:
		if d.dataDeviceMgr.Version() >= 4 {
			_ = d.dataDeviceMgr.Release()
		} else {
			d.dataDeviceMgr.DestroyProxy()
		}
		d.dataDeviceMgr = core.DataDeviceManager{}
		d.dataDeviceMgrName = 0
		d.hasDataDeviceMgr = false

	case !d.extMgr.IsZero() && d.hasExtMgr && d.extMgrName == name:
		_ = d.extMgr.Destroy()
		d.extMgr = wp.DataControlManagerV1{}
		d.extMgrName = 0
		d.hasExtMgr = false

	case !d.wlrMgr.IsZero() && d.hasWlrMgr && d.wlrMgrName == name:
		_ = d.wlrMgr.Destroy()
		d.wlrMgr = wlr.DataControlManagerV1{}
		d.wlrMgrName = 0
		d.hasWlrMgr = false
	}
}

// BindSeat attaches a bound wl_seat and creates data devices for any already-bound managers.
// Replacing a previously bound seat retires the old seat's devices and state first.
func (d *Device) BindSeat(seat core.Seat) {
	if d == nil || d.closed || seat.IsZero() {
		return
	}
	if !d.seat.IsZero() {
		if d.seat.ID() == seat.ID() && d.seat.Gen() == seat.Gen() && d.seat.RawPtr() == seat.RawPtr() {
			d.initDataDevice()
			d.initDataControl()
			return
		}
		d.UnbindSeat()
	}
	d.seat = seat
	d.initDataDevice()
	d.initDataControl()
}

// UnbindSeat detaches the current wl_seat and retires all seat-bound data devices,
// tracked offers, and owned clipboard sources so a replacement seat can be bound cleanly.
func (d *Device) UnbindSeat() {
	if d == nil || d.closed {
		return
	}
	d.seat = core.Seat{}
	d.ReleaseDnDOffer()
	hadSel := d.selection != nil
	d.selection = nil
	for id, off := range d.offers {
		delete(d.offers, id)
		off.Destroy()
	}
	prevCancel := d.clearOwnedProxies()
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
	if prevCancel != nil {
		prevCancel()
	}
	if hadSel && d.handler.OnSelection != nil {
		d.handler.OnSelection(nil)
	}
}

// InvalidateCoreSelection invalidates an active core wl_data_device selection
// offer (for example when keyboard focus leaves the client) if data control is
// not active, destroying the expired offer and notifying Handler.OnSelection(nil).
func (d *Device) InvalidateCoreSelection() {
	if d == nil || d.closed || d.HasDataControl() {
		return
	}
	if d.selection == nil || d.selection.origin != offerOriginCore {
		return
	}
	sel := d.selection
	d.selection = nil
	if d.dndOffer == nil || d.dndOffer.id != sel.id {
		delete(d.offers, sel.id)
		sel.Destroy()
	}
	if d.handler.OnSelection != nil {
		d.handler.OnSelection(nil)
	}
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
	return d != nil && d.ownedSrc != nil
}

func offerAllMIMEs(src selectionSource, mimes map[string][]byte) error {
	for m := range mimes {
		if err := src.Offer(m); err != nil {
			return err
		}
	}
	return nil
}

func cloneMIMEs(mimes map[string][]byte) map[string][]byte {
	if len(mimes) == 0 {
		return nil
	}
	cp := make(map[string][]byte, len(mimes))
	for k, v := range mimes {
		cp[k] = bytes.Clone(v)
	}
	return cp
}

// SetSelection takes clipboard ownership, advertising and asynchronously serving mimes.
// onCancelled is called when another client replaces the selection or ClearSelection/Close runs.
// If any Wayland request fails, the previous selection ownership is preserved intact.
func (d *Device) SetSelection(mimes map[string][]byte, serial uint32, onCancelled func()) error {
	if d == nil || d.closed {
		return wlx.ErrDestroyed
	}
	var (
		newSrc      selectionSource
		ownedOrigin offerOrigin
		ownedDevID  uint32
		ownedMIMEs  map[string][]byte
	)
	onSend := func(mime string, fd int) { d.serveFD(ownedMIMEs[mime], fd) }
	onSourceCancel := func(src selectionSource) {
		if d.ownedSrc != nil && d.ownedSrc.ID() == src.ID() {
			d.releaseOwned()
		}
	}

	switch {
	case !d.extMgr.IsZero() && !d.extDev.IsZero():
		src, err := d.extMgr.CreateDataSource()
		if err != nil {
			return err
		}
		if err := offerAllMIMEs(src, mimes); err != nil {
			_ = src.Destroy()
			return err
		}
		ownedMIMEs = cloneMIMEs(mimes)
		src.SetListener(wp.DataControlSourceV1Listener{
			Send:      onSend,
			Cancelled: func() { onSourceCancel(src) },
		})
		if err := d.extDev.SetSelection(src); err != nil {
			_ = src.Destroy()
			return err
		}
		newSrc = src
		ownedOrigin = offerOriginExt
		ownedDevID = d.extDev.ID()

	case !d.wlrMgr.IsZero() && !d.wlrDev.IsZero():
		src, err := d.wlrMgr.CreateDataSource()
		if err != nil {
			return err
		}
		if err := offerAllMIMEs(src, mimes); err != nil {
			_ = src.Destroy()
			return err
		}
		ownedMIMEs = cloneMIMEs(mimes)
		src.SetListener(wlr.DataControlSourceV1Listener{
			Send:      onSend,
			Cancelled: func() { onSourceCancel(src) },
		})
		if err := d.wlrDev.SetSelection(src); err != nil {
			_ = src.Destroy()
			return err
		}
		newSrc = src
		ownedOrigin = offerOriginWlr
		ownedDevID = d.wlrDev.ID()

	case !d.dataDeviceMgr.IsZero() && !d.dataDevice.IsZero():
		src, err := d.dataDeviceMgr.CreateDataSource()
		if err != nil {
			return err
		}
		if err := offerAllMIMEs(src, mimes); err != nil {
			_ = src.Destroy()
			return err
		}
		ownedMIMEs = cloneMIMEs(mimes)
		src.SetListener(core.DataSourceListener{
			Send:      onSend,
			Cancelled: func() { onSourceCancel(src) },
		})
		if err := d.dataDevice.SetSelection(src, serial); err != nil {
			_ = src.Destroy()
			return err
		}
		newSrc = src
		ownedOrigin = offerOriginCore
		ownedDevID = d.dataDevice.ID()

	default:
		return wlx.ErrUnsupported
	}

	// Install new ownership before invoking the previous owner's cancellation
	// callback so a reentrant SetSelection inside prevCancel supersedes cleanly.
	prevCancel := d.clearOwnedProxies()
	d.ownedSrc = newSrc
	d.ownedOrigin = ownedOrigin
	d.ownedDevID = ownedDevID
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
		sel := d.selection
		d.selection = nil
		if d.dndOffer == nil || d.dndOffer.id != sel.id {
			delete(d.offers, sel.id)
			sel.Destroy()
		}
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
	if err := offerAllMIMEs(src, mimes); err != nil {
		_ = src.Destroy()
		return nil, err
	}
	if src.Version() >= 3 && actions != 0 {
		if err := src.SetActions(actions); err != nil {
			_ = src.Destroy()
			return nil, err
		}
	}
	ownedMIMEs := cloneMIMEs(mimes)
	src.SetListener(core.DataSourceListener{
		Send: func(mime string, fd int) {
			d.serveFD(ownedMIMEs[mime], fd)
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
	d.seat = core.Seat{}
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
	d.extMgrName = 0
	d.hasExtMgr = false
	if !d.wlrMgr.IsZero() {
		_ = d.wlrMgr.Destroy()
		d.wlrMgr = wlr.DataControlManagerV1{}
	}
	d.wlrMgrName = 0
	d.hasWlrMgr = false
	if !d.dataDeviceMgr.IsZero() {
		if d.dataDeviceMgr.Version() >= 4 {
			_ = d.dataDeviceMgr.Release()
		} else {
			d.dataDeviceMgr.DestroyProxy()
		}
		d.dataDeviceMgr = core.DataDeviceManager{}
	}
	d.dataDeviceMgrName = 0
	d.hasDataDeviceMgr = false
}

func (d *Device) clearOwnedProxies() func() {
	if d.ownedSrc != nil {
		_ = d.ownedSrc.Destroy()
		d.ownedSrc = nil
	}
	d.ownedOrigin = 0
	d.ownedDevID = 0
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
	devID := dev.ID()
	dev.SetListener(core.DataDeviceListener{
		DataOffer: func(o core.DataOffer) {
			d.registerWLOffer(devID, o)
		},
		Enter: func(serial uint32, surf core.Surface, x, y wlx.Fixed, offer core.DataOffer) {
			if d.closed || d.dataDevice.ID() != devID {
				return
			}
			d.ReleaseDnDOffer()
			d.dndOffer = d.offers[offer.ID()]
			d.sweepUnreferencedOffers(offerOriginCore, devID)
			if d.handler.DnDEnter != nil {
				d.handler.DnDEnter(serial, surf, x.Float64(), y.Float64(), d.dndOffer)
			}
		},
		Leave: func() {
			if d.closed || d.dataDevice.ID() != devID {
				return
			}
			if d.handler.DnDLeave != nil {
				d.handler.DnDLeave()
			}
			d.ReleaseDnDOffer()
		},
		Motion: func(ms uint32, x, y wlx.Fixed) {
			if d.closed || d.dataDevice.ID() != devID {
				return
			}
			if d.handler.DnDMotion != nil {
				d.handler.DnDMotion(ms, x.Float64(), y.Float64())
			}
		},
		Drop: func() {
			if d.closed || d.dataDevice.ID() != devID {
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
			if d.closed || d.dataDevice.ID() != devID {
				return
			}
			id := offer.ID()
			if d.HasDataControl() {
				// Prefer data-control device for selection tracking (works unfocused),
				// but still destroy unused wl_data_offer proxies so they do not leak.
				d.dropOffer(id)
				d.sweepUnreferencedOffers(offerOriginCore, devID)
				return
			}
			d.setSelection(offerOriginCore, devID, id)
		},
	})
}

func (d *Device) initDataControl() {
	if d.closed || d.seat.IsZero() {
		return
	}
	// Never destroy a live zwlr_data_control_device_v1 to hot-swap to ext:
	// under libwayland-client, destroying a proxy while server-created
	// data_offer(new_id) events may be in flight turns it into WL_ZOMBIE_OBJECT,
	// discarding those new_ids without advancing server_entries and causing
	// EINVAL ("not a valid new object id") on the next live data_offer.
	if !d.extDev.IsZero() || !d.wlrDev.IsZero() {
		return
	}
	if !d.extMgr.IsZero() {
		dev, err := d.extMgr.GetDataDevice(d.seat)
		if err != nil {
			return
		}
		d.extDev = dev
		devID := dev.ID()
		dev.SetListener(wp.DataControlDeviceV1Listener{
			DataOffer: func(o wp.DataControlOfferV1) {
				d.registerExtOffer(devID, o)
			},
			Selection: func(offer wp.DataControlOfferV1) {
				if !d.closed && d.extDev.ID() == devID {
					d.setSelection(offerOriginExt, devID, offer.ID())
				}
			},
			Finished: func() {
				if d.closed || d.extDev.ID() != devID {
					return
				}
				_ = dev.Destroy()
				d.extDev = wp.DataControlDeviceV1{}
				d.retireFinishedDevice(offerOriginExt, devID)
			},
			PrimarySelection: func(offer wp.DataControlOfferV1) {
				if !d.closed && d.extDev.ID() == devID {
					d.dropOffer(offer.ID())
				}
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
		devID := dev.ID()
		dev.SetListener(wlr.DataControlDeviceV1Listener{
			DataOffer: func(o wlr.DataControlOfferV1) {
				d.registerWlrOffer(devID, o)
			},
			Selection: func(offer wlr.DataControlOfferV1) {
				if !d.closed && d.wlrDev.ID() == devID {
					d.setSelection(offerOriginWlr, devID, offer.ID())
				}
			},
			Finished: func() {
				if d.closed || d.wlrDev.ID() != devID {
					return
				}
				_ = dev.Destroy()
				d.wlrDev = wlr.DataControlDeviceV1{}
				d.retireFinishedDevice(offerOriginWlr, devID)
				// Only upgrade to ext_data_control_v1 if available; never recreate
				// zwlr_data_control_device_v1 in a loop when finished arrives.
				if !d.extMgr.IsZero() {
					d.initDataControl()
				}
			},
			PrimarySelection: func(offer wlr.DataControlOfferV1) {
				if !d.closed && d.wlrDev.ID() == devID {
					d.dropOffer(offer.ID())
				}
			},
		})
	}
}

func (d *Device) retireFinishedDevice(origin offerOrigin, devID uint32) {
	hadSel := false
	if d.selection != nil && d.selection.origin == origin && d.selection.devID == devID {
		sel := d.selection
		d.selection = nil
		if d.dndOffer == nil || d.dndOffer.id != sel.id {
			delete(d.offers, sel.id)
			sel.Destroy()
		}
		hadSel = true
	}
	d.sweepUnreferencedOffers(origin, devID)
	var prevCancel func()
	if d.ownedSrc != nil && d.ownedOrigin == origin && d.ownedDevID == devID {
		prevCancel = d.clearOwnedProxies()
	}
	if prevCancel != nil {
		prevCancel()
	}
	if hadSel && d.handler.OnSelection != nil {
		d.handler.OnSelection(nil)
	}
}

func (d *Device) trackOffer(raw rawOffer, wl core.DataOffer, origin offerOrigin, devID uint32) *Offer {
	off := &Offer{conn: d.conn, id: raw.ID(), raw: raw, wl: wl, origin: origin, devID: devID}
	d.offers[off.id] = off
	return off
}

func (d *Device) registerWLOffer(devID uint32, o core.DataOffer) {
	if o.IsZero() {
		return
	}
	if d.closed || d.dataDevice.ID() != devID {
		_ = o.Destroy()
		return
	}
	off := d.trackOffer(o, o, offerOriginCore, devID)
	o.SetListener(core.DataOfferListener{
		Offer:         func(mime string) { off.mimes = append(off.mimes, mime) },
		SourceActions: func(actions uint32) { off.sourceActions = actions },
		Action:        func(action uint32) { off.action = action },
	})
}

func (d *Device) registerExtOffer(devID uint32, o wp.DataControlOfferV1) {
	if o.IsZero() {
		return
	}
	if d.closed || d.extDev.ID() != devID {
		_ = o.Destroy()
		return
	}
	off := d.trackOffer(o, core.DataOffer{}, offerOriginExt, devID)
	o.SetListener(wp.DataControlOfferV1Listener{
		Offer: func(mime string) { off.mimes = append(off.mimes, mime) },
	})
}

func (d *Device) registerWlrOffer(devID uint32, o wlr.DataControlOfferV1) {
	if o.IsZero() {
		return
	}
	if d.closed || d.wlrDev.ID() != devID {
		_ = o.Destroy()
		return
	}
	off := d.trackOffer(o, core.DataOffer{}, offerOriginWlr, devID)
	o.SetListener(wlr.DataControlOfferV1Listener{
		Offer: func(mime string) { off.mimes = append(off.mimes, mime) },
	})
}

func (d *Device) setSelection(origin offerOrigin, devID, id uint32) {
	prev := d.selection
	if id == 0 {
		d.selection = nil
	} else {
		d.selection = d.offers[id]
	}
	if prev != nil && prev != d.selection && prev != d.dndOffer {
		delete(d.offers, prev.id)
		prev.Destroy()
	}
	d.sweepUnreferencedOffers(origin, devID)
	if d.handler.OnSelection != nil {
		d.handler.OnSelection(d.selection)
	}
}

func (d *Device) sweepUnreferencedOffers(origin offerOrigin, devID uint32) {
	for id, off := range d.offers {
		if off == d.selection || off == d.dndOffer {
			continue
		}
		if off.origin == origin && off.devID == devID {
			delete(d.offers, id)
			off.Destroy()
		}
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

func writeAllFD(fd int, payload []byte, totalTimeout, stallTimeout time.Duration) {
	if totalTimeout <= 0 {
		totalTimeout = defaultSendTotalTimeout
	}
	if stallTimeout <= 0 {
		stallTimeout = defaultSendStallTimeout
	}
	_ = unix.SetNonblock(fd, true)
	deadline := time.Now().Add(totalTimeout)
	for len(payload) > 0 {
		if !time.Now().Before(deadline) {
			break
		}
		n, err := unix.Write(fd, payload)
		if n > 0 {
			payload = payload[n:]
		}
		if len(payload) == 0 {
			break
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			rem := time.Until(deadline)
			if rem <= 0 {
				break
			}
			wait := min(stallTimeout, rem)
			ms := int(wait.Milliseconds())
			if ms <= 0 {
				ms = 1
			}
			pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
			ready, perr := unix.Poll(pfd, ms)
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

func (d *Device) serveFD(payload []byte, fd int) {
	sem := d.sendSem
	if sem == nil {
		sem = fallbackSendSem
	}
	totalTimeout := d.sendTotalTimeout
	if totalTimeout <= 0 {
		totalTimeout = defaultSendTotalTimeout
	}
	stallTimeout := d.sendStallTimeout
	if stallTimeout <= 0 {
		stallTimeout = defaultSendStallTimeout
	}
	select {
	case sem <- struct{}{}:
	default:
		_ = unix.Close(fd)
		return
	}
	go func() {
		defer func() {
			_ = unix.Close(fd)
			<-sem
		}()
		writeAllFD(fd, payload, totalTimeout, stallTimeout)
	}()
}
