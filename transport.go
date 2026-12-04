package wlx

import (
	"errors"
	"fmt"
)

// ErrUnsupported indicates a requested backend or capability is unavailable.
var ErrUnsupported = errors.New("wlx: unsupported")

// ErrDestroyed indicates a request was attempted on a destroyed object.
var ErrDestroyed = errors.New("wlx: object destroyed")

// ErrDisconnected indicates the Wayland display connection is closed or broken.
var ErrDisconnected = errors.New("wlx: disconnected")

// ProtocolError reports a fatal wl_display.error event sent by the compositor.
type ProtocolError struct {
	ObjectID  uint32
	Interface string
	Code      uint32
	Message   string
}

func (e *ProtocolError) Error() string {
	if e.Interface != "" {
		return fmt.Sprintf("wlx: protocol error on %s@%d (code %d): %s", e.Interface, e.ObjectID, e.Code, e.Message)
	}
	return fmt.Sprintf("wlx: protocol error on object@%d (code %d): %s", e.ObjectID, e.Code, e.Message)
}

// ArgKind identifies the Wayland wire/ABI type of a message argument.
type ArgKind uint8

const (
	ArgInt ArgKind = iota
	ArgUint
	ArgFixed
	ArgString
	ArgObject
	ArgNewID
	ArgArray
	ArgFD
)

// Arg is a single marshaled or unmarshaled Wayland argument.
//
// For ArgString, HasStr distinguishes an empty string "" (HasStr == true) from
// a NULL nullable string (HasStr == false).
// For ArgArray, Bytes is borrowed from the transport read buffer during an
// EventHandler callback; callers retaining the slice must copy it.
// For ArgFD in incoming events, FD ownership transfers to the EventHandler.
type Arg struct {
	Kind   ArgKind
	U64    uint64
	Str    string
	HasStr bool
	Bytes  []byte
	Obj    Object
}

func IntArg(v int32) Arg       { return Arg{Kind: ArgInt, U64: uint64(uint32(v))} }
func UintArg(v uint32) Arg     { return Arg{Kind: ArgUint, U64: uint64(v)} }
func FixedArg(v Fixed) Arg     { return Arg{Kind: ArgFixed, U64: uint64(uint32(v))} }
func StringArg(v string) Arg   { return Arg{Kind: ArgString, Str: v, HasStr: true} }
func OptStringArg(v *string) Arg {
	if v == nil {
		return Arg{Kind: ArgString, HasStr: false}
	}
	return Arg{Kind: ArgString, Str: *v, HasStr: true}
}
func ObjectArg(v Object) Arg { return Arg{Kind: ArgObject, Obj: v} }
func NewIDArg() Arg          { return Arg{Kind: ArgNewID} }
func ArrayArg(v []byte) Arg  { return Arg{Kind: ArgArray, Bytes: v} }
func FDArg(fd int) Arg       { return Arg{Kind: ArgFD, U64: uint64(uint32(int32(fd)))} }

func (a Arg) Int() int32     { return int32(uint32(a.U64)) }
func (a Arg) Uint() uint32   { return uint32(a.U64) }
func (a Arg) Fixed() Fixed   { return Fixed(int32(uint32(a.U64))) }
func (a Arg) FD() int        { return int(int32(uint32(a.U64))) }
func (a Arg) String() string { return a.Str }
func (a Arg) OptString() *string {
	if !a.HasStr {
		return nil
	}
	s := a.Str
	return &s
}

// MsgDesc describes a single Wayland request or event.
// Generated static MsgDesc tables are shared by both wire and sys backends.
type MsgDesc struct {
	Name         string
	Signature    string           // Exact libwayland wl_message.signature (including since & '?' prefixes).
	Types        []*InterfaceDesc // Length matches argument count in Signature (nil for non-object args).
	Args         []ArgKind        // Expanded wire/ABI argument kinds (untyped new_id expanded to string,uint,new_id).
	Nullable     []bool           // Per-arg allow-null mask (len == len(Args) or nil if none nullable).
	Since        uint32
	IsDestructor bool
	FDCount      uint8
	NewIDIndex   int8 // Index into Args of ArgNewID, or -1 if none.
	UntypedNewID bool // True when XML new_id had no interface attribute (e.g. wl_registry.bind).
}

// InterfaceDesc describes a Wayland protocol interface.
// Generated static InterfaceDesc values are immutable singletons.
type InterfaceDesc struct {
	Name     string
	Version  uint32
	IsCore   bool // True for wayland.xml core interfaces (dlsym'd by sys backend).
	Requests []MsgDesc
	Events   []MsgDesc
}

// MarshalFlags controls request marshaling behavior.
type MarshalFlags uint32

const (
	// MarshalDestroy atomically destroys the proxy after marshaling a destructor request.
	MarshalDestroy MarshalFlags = 1 << 0
)

// EventHandler receives decoded events for an Object.
type EventHandler func(opcode uint16, args []Arg)

// Object is a lightweight value handle to a Wayland protocol object.
// A zero Object represents a NULL Wayland object argument.
type Object struct {
	conn    Transport
	iface   *InterfaceDesc
	raw     uintptr // sys backend: wl_proxy* (or wl_display*); 0 on wire backend.
	id      uint32
	version uint32
}

// NewObject constructs an Object handle. Intended for Transport implementations.
func NewObject(conn Transport, iface *InterfaceDesc, id, version uint32, raw uintptr) Object {
	return Object{
		conn:    conn,
		iface:   iface,
		raw:     raw,
		id:      id,
		version: version,
	}
}

func (o Object) IsZero() bool              { return o.conn == nil && o.id == 0 && o.raw == 0 }
func (o Object) Conn() Transport           { return o.conn }
func (o Object) Interface() *InterfaceDesc { return o.iface }
func (o Object) ID() uint32                { return o.id }
func (o Object) Version() uint32           { return o.version }
func (o Object) RawPtr() uintptr           { return o.raw }

// SetHandler registers a raw event handler for o.
func (o Object) SetHandler(fn EventHandler) {
	if o.conn != nil {
		o.conn.SetHandler(o, fn)
	}
}

// Marshal sends a request on o through its owning Transport.
func (o Object) Marshal(opcode uint16, newIface *InterfaceDesc, newVersion uint32, flags MarshalFlags, args []Arg) (Object, error) {
	if o.conn == nil {
		return Object{}, ErrDestroyed
	}
	return o.conn.Marshal(o, opcode, newIface, newVersion, flags, args)
}

// DestroyProxy destroys o locally without sending a Wayland destructor request.
// Use only for objects that have no protocol destructor request (e.g. wl_callback).
func (o Object) DestroyProxy() {
	if o.conn != nil {
		o.conn.DestroyProxy(o)
	}
}

// Transport is the low-level Wayland connection contract implemented by
// wlx/wire (pure Go socket) and wlx/sys (libwayland-client via purego+c0).
type Transport interface {
	// BackendName returns "wire" or "sys".
	BackendName() string

	// Display returns the root wl_display Object (ID 1).
	Display() Object

	// DisplayFD returns the underlying Wayland socket file descriptor for polling.
	DisplayFD() int

	// Marshal sends a Wayland request on obj.
	// If the request creates a new object, newIface and newVersion describe it
	// and the created Object is returned.
	Marshal(obj Object, opcode uint16, newIface *InterfaceDesc, newVersion uint32, flags MarshalFlags, args []Arg) (Object, error)

	// SetHandler registers or replaces the event callback for obj.
	SetHandler(obj Object, fn EventHandler)

	// DestroyProxy tears down local proxy state without sending a request.
	DestroyProxy(obj Object)

	// Flush writes all queued outbound requests and FDs to the compositor socket.
	Flush() error

	// Roundtrip sends wl_display.sync and dispatches until the server replies.
	Roundtrip() error

	// PrepareRead prepares to read events from the display FD.
	// Returns false if pending events are already queued and must be dispatched
	// with DispatchPending before polling.
	PrepareRead() (ready bool, err error)

	// ReadEvents reads available events from the socket after PrepareRead succeeded.
	ReadEvents() error

	// CancelRead cancels a previous PrepareRead when polling was interrupted.
	CancelRead()

	// DispatchPending dispatches all already-read queued events without blocking.
	DispatchPending() error

	// Err returns any fatal protocol or I/O error observed on the connection.
	Err() error

	// Close closes the Wayland connection and releases transport resources.
	Close() error
}

// NativeHandles is optionally implemented by Transports backed by libwayland-client
// (wlx/sys), allowing integration with C graphics WSI APIs such as VK_KHR_wayland_surface.
type NativeHandles interface {
	RawDisplay() uintptr
	RawSurface(obj Object) uintptr
}
