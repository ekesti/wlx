//go:build linux

// Package ime implements a double-buffered zwp_text_input_v3 client with
// UTF-8-safe 4000-byte surrounding-text clamping, commit serial matching,
// enable/disable state tracking, and reentrant Sync deferral during done callbacks.
package ime

import (
	"errors"
	"unicode/utf8"

	"ekesti.dev/wlx"
	"ekesti.dev/wlx/proto/core"
	"ekesti.dev/wlx/proto/zwp"
	"golang.org/x/sys/unix"
)

// MaxSurroundingBytes is the zwp_text_input_v3 protocol limit for surrounding text.
const MaxSurroundingBytes = 4000

// Event represents an atomic double-buffered IME update delivered on zwp_text_input_v3.done.
type Event struct {
	HasPreedit   bool
	Preedit      string
	PreeditBeg   int32
	PreeditEnd   int32
	HasCommit    bool
	Commit       string
	HasDelete    bool
	DeleteBefore uint32
	DeleteAfter  uint32
}

// State describes the client's desired zwp_text_input_v3 state to commit via Client.Sync.
type State struct {
	Enabled bool
	// Reset forces a fresh zwp_text_input_v3.enable even if already enabled
	// (e.g. when focus switches directly between two text fields on the same surface).
	Reset          bool
	HasSurrounding bool
	Surrounding    string
	CursorByte     int
	AnchorByte     int
	// ChangeCause is zwp_text_input_v3::change_cause (0 = input_method, 1 = other).
	ChangeCause    uint32
	ContentHint    uint32
	ContentPurpose uint32
	CursorX        int32
	CursorY        int32
	CursorW        int32
	CursorH        int32
}

// Handler receives zwp_text_input_v3 focus and committed IME events.
// Every callback is optional.
type Handler struct {
	Enter     func(surface core.Surface)
	Leave     func(surface core.Surface)
	Done      func(ev Event)
	SyncError func(err error)
}

// Client manages zwp_text_input_manager_v3 and a per-seat zwp_text_input_v3 object.
type Client struct {
	conn       wlx.Transport
	handler    Handler
	mgr        zwp.TextInputManagerV3
	mgrName    uint32
	hasMgrName bool
	seat       core.Seat
	ti         zwp.TextInputV3

	pending         Event
	enabled         bool
	sentSurrounding bool
	commitSerial    uint32
	inDone          bool
	syncDeferred    bool
	deferredSt      State
	closed          bool
}

// New creates an IME Client attached to conn.
func New(conn wlx.Transport, handler Handler) *Client {
	return &Client{
		conn:    conn,
		handler: handler,
	}
}

// HandleGlobal binds zwp_text_input_manager_v3 from wl_registry.global.
// Returns true if the global was handled.
func (c *Client) HandleGlobal(reg core.Registry, name uint32, iface string, _ uint32) bool {
	if c.closed || iface != zwp.TextInputManagerV3Interface.Name {
		return false
	}
	if !c.mgr.IsZero() {
		return true
	}
	obj, err := reg.Bind(name, &zwp.TextInputManagerV3Interface, 1)
	if err != nil {
		return true
	}
	c.mgr = zwp.TextInputManagerV3FromObject(obj)
	c.mgrName = name
	c.hasMgrName = true
	c.init()
	return true
}

// HandleGlobalRemove retires the bound zwp_text_input_manager_v3 and its
// per-seat zwp_text_input_v3 if registry name matches so a replacement can bind.
func (c *Client) HandleGlobalRemove(name uint32) {
	if c == nil || c.closed {
		return
	}
	if !c.mgr.IsZero() && c.hasMgrName && c.mgrName == name {
		c.retireTextInput()
		_ = c.mgr.Destroy()
		c.mgr = zwp.TextInputManagerV3{}
		c.mgrName = 0
		c.hasMgrName = false
	}
}

// BindSeat attaches a bound wl_seat and creates zwp_text_input_v3 if the manager is bound.
// Replacing a previously bound seat retires the old seat's zwp_text_input_v3 first.
func (c *Client) BindSeat(seat core.Seat) {
	if c == nil || c.closed || seat.IsZero() {
		return
	}
	if !c.seat.IsZero() {
		if c.seat.ID() == seat.ID() && c.seat.Gen() == seat.Gen() && c.seat.RawPtr() == seat.RawPtr() {
			c.init()
			return
		}
		c.UnbindSeat()
	}
	c.seat = seat
	c.init()
}

// UnbindSeat detaches the current wl_seat and destroys any per-seat zwp_text_input_v3,
// resetting cached IME synchronization state.
func (c *Client) UnbindSeat() {
	if c == nil || c.closed {
		return
	}
	c.seat = core.Seat{}
	c.retireTextInput()
}

// Available reports whether zwp_text_input_manager_v3 is bound.
func (c *Client) Available() bool { return c != nil && !c.mgr.IsZero() }

// Close destroys the bound zwp_text_input_v3 and manager objects, if any.
func (c *Client) Close() {
	if c == nil || c.closed {
		return
	}
	c.closed = true
	c.retireTextInput()
	c.seat = core.Seat{}
	if !c.mgr.IsZero() {
		_ = c.mgr.Destroy()
		c.mgr = zwp.TextInputManagerV3{}
	}
	c.mgrName = 0
	c.hasMgrName = false
}

func (c *Client) retireTextInput() {
	if !c.ti.IsZero() {
		_ = c.ti.Destroy()
		c.ti = zwp.TextInputV3{}
	}
	c.pending = Event{}
	c.enabled = false
	c.sentSurrounding = false
	c.commitSerial = 0
	c.syncDeferred = false
	c.deferredSt = State{}
}

func (c *Client) commit() error {
	if c.ti.IsZero() {
		return wlx.ErrDestroyed
	}
	if err := c.ti.Commit(); err != nil {
		return err
	}
	c.commitSerial++
	if c.conn != nil {
		if err := c.conn.TryFlush(); err != nil && !errors.Is(err, unix.EAGAIN) {
			return err
		}
	}
	return nil
}

func (c *Client) init() {
	if c.closed || c.mgr.IsZero() || c.seat.IsZero() || !c.ti.IsZero() {
		return
	}
	ti, err := c.mgr.GetTextInput(c.seat)
	if err != nil {
		return
	}
	c.ti = ti
	c.commitSerial = 0
	ti.SetListener(zwp.TextInputV3Listener{
		Enter: func(surf core.Surface) {
			if c.closed || c.ti.ID() != ti.ID() {
				return
			}
			c.pending = Event{}
			c.enabled = false
			c.sentSurrounding = false
			c.syncDeferred = false
			if c.handler.Enter != nil {
				c.handler.Enter(surf)
			}
		},
		Leave: func(surf core.Surface) {
			if c.closed || c.ti.ID() != ti.ID() {
				return
			}
			c.pending = Event{}
			c.syncDeferred = false
			if c.handler.Leave != nil {
				c.handler.Leave(surf)
			}
			if !c.ti.IsZero() && c.ti.ID() == ti.ID() && c.enabled {
				if err := c.ti.Disable(); err == nil {
					if err := c.commit(); err == nil {
						c.enabled = false
						c.sentSurrounding = false
					}
				}
			}
		},
		PreeditString: func(text *string, cursorBegin, cursorEnd int32) {
			if c.closed || c.ti.ID() != ti.ID() {
				return
			}
			c.pending.HasPreedit = true
			if text != nil {
				c.pending.Preedit = *text
			} else {
				c.pending.Preedit = ""
			}
			c.pending.PreeditBeg = cursorBegin
			c.pending.PreeditEnd = cursorEnd
		},
		CommitString: func(text *string) {
			if c.closed || c.ti.ID() != ti.ID() {
				return
			}
			c.pending.HasCommit = true
			if text != nil {
				c.pending.Commit = *text
			} else {
				c.pending.Commit = ""
			}
		},
		DeleteSurroundingText: func(beforeLength, afterLength uint32) {
			if c.closed || c.ti.ID() != ti.ID() {
				return
			}
			c.pending.HasDelete = true
			c.pending.DeleteBefore = beforeLength
			c.pending.DeleteAfter = afterLength
		},
		Done: func(serial uint32) {
			if c.closed || c.ti.ID() != ti.ID() {
				return
			}
			ev := c.pending
			c.pending = Event{}
			c.inDone = true
			if c.handler.Done != nil {
				c.handler.Done(ev)
			}
			c.inDone = false
			// Per zwp_text_input_v3, hold ordinary property updates until done serial
			// matches our commit count, but apply lifecycle changes (disable/reset)
			// immediately so focus loss or field switches never leave stale sessions active.
			if c.syncDeferred && (serial == c.commitSerial || !c.deferredSt.Enabled || c.deferredSt.Reset) {
				st := c.deferredSt
				c.syncDeferred = false
				if err := c.SyncErr(st); err != nil && c.handler.SyncError != nil {
					c.handler.SyncError(err)
				}
			}
		},
	})
}

// Sync applies st to the compositor and commits. If called reentrantly from
// inside Handler.Done, the commit is deferred until Done finishes with a
// matching serial. Callers that need marshalling/protocol errors should use SyncErr.
func (c *Client) Sync(st State) {
	_ = c.SyncErr(st)
}

// SyncErr applies st to the compositor and commits, checking every protocol request
// error and updating cached state only after successful submission. If surrounding
// text fails to marshal (for example due to an embedded NUL), stale compositor
// surrounding text is cleared via enable and the marshalling error is returned.
func (c *Client) SyncErr(st State) error {
	if c == nil || c.closed {
		return wlx.ErrDestroyed
	}
	if c.ti.IsZero() {
		return nil
	}
	if c.inDone {
		if c.syncDeferred && c.deferredSt.Reset && st.Enabled {
			st.Reset = true
		}
		c.deferredSt = st
		c.syncDeferred = true
		return nil
	}
	c.syncDeferred = false
	if !st.Enabled {
		if c.enabled {
			if err := c.ti.Disable(); err != nil {
				return err
			}
			if err := c.commit(); err != nil {
				return err
			}
			c.enabled = false
			c.sentSurrounding = false
		}
		return nil
	}
	var clampedText string
	var clampedCur, clampedAnc int
	var hasClamped bool
	invalidateSurrounding := false
	if st.HasSurrounding {
		clampedText, clampedCur, clampedAnc, hasClamped = ClampSurroundingText(st.Surrounding, st.CursorByte, st.AnchorByte)
		if !hasClamped && c.sentSurrounding {
			// Selection grew past 4000 bytes: re-enable to clear stale surrounding
			// text on the compositor rather than leaving obsolete offsets active.
			invalidateSurrounding = true
		}
	} else if c.sentSurrounding {
		invalidateSurrounding = true
	}

	nextEnabled := c.enabled
	nextSentSurrounding := c.sentSurrounding
	sentEnable := false
	if !c.enabled || st.Reset || invalidateSurrounding {
		if err := c.ti.Enable(); err != nil {
			return err
		}
		sentEnable = true
		nextEnabled = true
		nextSentSurrounding = false
	}

	var surrErr error
	if hasClamped {
		if err := c.ti.SetSurroundingText(clampedText, int32(clampedCur), int32(clampedAnc)); err != nil {
			surrErr = err
			if nextSentSurrounding && !sentEnable {
				if enableErr := c.ti.Enable(); enableErr != nil {
					return enableErr
				}
				sentEnable = true
			}
			nextSentSurrounding = false
		} else {
			nextSentSurrounding = true
			if err := c.ti.SetTextChangeCause(st.ChangeCause); err != nil {
				return err
			}
		}
	} else if st.ChangeCause != 0 {
		if err := c.ti.SetTextChangeCause(st.ChangeCause); err != nil {
			return err
		}
	}
	if err := c.ti.SetContentType(st.ContentHint, st.ContentPurpose); err != nil {
		return err
	}
	if err := c.ti.SetCursorRectangle(st.CursorX, st.CursorY, max(st.CursorW, 1), max(st.CursorH, 1)); err != nil {
		return err
	}
	if err := c.commit(); err != nil {
		return err
	}
	c.enabled = nextEnabled
	c.sentSurrounding = nextSentSurrounding
	return surrErr
}

// ClampSurroundingText fits text (including both cursorByte and anchorByte)
// into at most MaxSurroundingBytes (4000) UTF-8 bytes without splitting code
// points. Returns ok=false if the selection span between cursorByte and
// anchorByte itself exceeds MaxSurroundingBytes (so callers should omit
// set_surrounding_text rather than advertising a truncated selection).
func ClampSurroundingText(text string, cursorByte, anchorByte int) (string, int, int, bool) {
	cur := min(max(cursorByte, 0), len(text))
	anc := min(max(anchorByte, 0), len(text))
	if len(text) <= MaxSurroundingBytes {
		return text, cur, anc, true
	}
	lo, hi := min(cur, anc), max(cur, anc)
	if hi-lo > MaxSurroundingBytes {
		return "", 0, 0, false
	}
	mid := lo + (hi-lo)/2
	start := max(mid-MaxSurroundingBytes/2, 0)
	end := min(start+MaxSurroundingBytes, len(text))
	start = max(end-MaxSurroundingBytes, 0)
	for start < lo && !utf8.RuneStart(text[start]) {
		start++
	}
	for end > hi && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	if start > lo || end < hi || end-start > MaxSurroundingBytes {
		return "", 0, 0, false
	}
	return text[start:end], cur - start, anc - start, true
}
