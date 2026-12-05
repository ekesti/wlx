//go:build linux

// Package ime implements a double-buffered zwp_text_input_v3 client with
// UTF-8-safe 4000-byte surrounding-text clamping, enable/disable state tracking,
// and reentrant Sync deferral during done callbacks.
package ime

import (
	"unicode/utf8"

	"github.com/ekesti/wlx"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/zwp"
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
	Enabled        bool
	HasSurrounding bool
	Surrounding    string
	CursorByte     int
	AnchorByte     int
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
	Enter func(surface core.Surface)
	Leave func(surface core.Surface)
	Done  func(ev Event)
}

// Client manages zwp_text_input_manager_v3 and a per-seat zwp_text_input_v3 object.
type Client struct {
	conn    wlx.Transport
	handler Handler
	mgr     zwp.TextInputManagerV3
	seat    core.Seat
	ti      zwp.TextInputV3

	pending      Event
	enabled      bool
	inDone       bool
	syncDeferred bool
	deferredSt   State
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
	if iface != zwp.TextInputManagerV3Interface.Name {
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
	c.init()
	return true
}

// BindSeat attaches a bound wl_seat and creates zwp_text_input_v3 if the manager is bound.
func (c *Client) BindSeat(seat core.Seat) {
	if seat.IsZero() {
		return
	}
	c.seat = seat
	c.init()
}

// Available reports whether zwp_text_input_manager_v3 is bound.
func (c *Client) Available() bool { return c != nil && !c.mgr.IsZero() }

// Close destroys the bound zwp_text_input_v3 object, if any.
func (c *Client) Close() {
	if c == nil {
		return
	}
	if !c.ti.IsZero() {
		_ = c.ti.Destroy()
		c.ti = zwp.TextInputV3{}
	}
	c.enabled = false
	c.pending = Event{}
	c.syncDeferred = false
}

func (c *Client) init() {
	if c.mgr.IsZero() || c.seat.IsZero() || !c.ti.IsZero() {
		return
	}
	ti, err := c.mgr.GetTextInput(c.seat)
	if err != nil {
		return
	}
	c.ti = ti
	ti.SetListener(zwp.TextInputV3Listener{
		Enter: func(surf core.Surface) {
			c.pending = Event{}
			c.enabled = false
			c.syncDeferred = false
			if c.handler.Enter != nil {
				c.handler.Enter(surf)
			}
		},
		Leave: func(surf core.Surface) {
			c.pending = Event{}
			c.syncDeferred = false
			if c.handler.Leave != nil {
				c.handler.Leave(surf)
			}
			if !c.ti.IsZero() && c.enabled {
				c.enabled = false
				_ = c.ti.Disable()
				_ = c.ti.Commit()
				if c.conn != nil {
					_ = c.conn.Flush()
				}
			}
		},
		PreeditString: func(text *string, cursorBegin, cursorEnd int32) {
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
			c.pending.HasCommit = true
			if text != nil {
				c.pending.Commit = *text
			} else {
				c.pending.Commit = ""
			}
		},
		DeleteSurroundingText: func(beforeLength, afterLength uint32) {
			c.pending.HasDelete = true
			c.pending.DeleteBefore = beforeLength
			c.pending.DeleteAfter = afterLength
		},
		Done: func(_ uint32) {
			ev := c.pending
			c.pending = Event{}
			c.inDone = true
			if c.handler.Done != nil {
				c.handler.Done(ev)
			}
			c.inDone = false
			if c.syncDeferred {
				st := c.deferredSt
				c.syncDeferred = false
				c.Sync(st)
			}
		},
	})
}

// Sync applies st to the compositor and commits. If called reentrantly from
// inside Handler.Done, the commit is deferred until Done finishes.
func (c *Client) Sync(st State) {
	if c == nil || c.ti.IsZero() {
		return
	}
	if c.inDone {
		c.deferredSt = st
		c.syncDeferred = true
		return
	}
	if !st.Enabled {
		if c.enabled {
			c.enabled = false
			_ = c.ti.Disable()
			_ = c.ti.Commit()
			if c.conn != nil {
				_ = c.conn.Flush()
			}
		}
		return
	}
	if !c.enabled {
		c.enabled = true
		_ = c.ti.Enable()
	}
	if st.HasSurrounding {
		text, cur, anc := ClampSurroundingText(st.Surrounding, st.CursorByte, st.AnchorByte)
		_ = c.ti.SetSurroundingText(text, int32(cur), int32(anc))
	}
	_ = c.ti.SetContentType(st.ContentHint, st.ContentPurpose)
	_ = c.ti.SetCursorRectangle(st.CursorX, st.CursorY, max(st.CursorW, 1), max(st.CursorH, 1))
	_ = c.ti.Commit()
	if c.conn != nil {
		_ = c.conn.Flush()
	}
}

// ClampSurroundingText truncates text to at most MaxSurroundingBytes (4000) bytes
// centered on cursorByte without splitting UTF-8 code points, returning the
// clamped substring and adjusted byte offsets.
func ClampSurroundingText(text string, cursorByte, anchorByte int) (string, int, int) {
	if len(text) <= MaxSurroundingBytes {
		return text, min(max(cursorByte, 0), len(text)), min(max(anchorByte, 0), len(text))
	}
	center := min(max(cursorByte, 0), len(text))
	start := max(center-MaxSurroundingBytes/2, 0)
	end := min(start+MaxSurroundingBytes, len(text))
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	text = text[start:end]
	return text, min(max(cursorByte-start, 0), len(text)), min(max(anchorByte-start, 0), len(text))
}
