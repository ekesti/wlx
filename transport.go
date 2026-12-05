package wlx

import (
	"errors"
	"fmt"
	"sync"
)

// MaxClosureArgs matches libwayland's WL_CLOSURE_MAX_ARGS.
const MaxClosureArgs = 20

var argBufPool = sync.Pool{
	New: func() any { return new([MaxClosureArgs]Arg) },
}

// AcquireArgs borrows a zeroed argument buffer for marshaling requests or
// dispatching events without heap allocation. Callers must return it with
// ReleaseArgs after the synchronous Marshal or EventHandler call completes.
func AcquireArgs() *[MaxClosureArgs]Arg {
	return argBufPool.Get().(*[MaxClosureArgs]Arg)
}

// ReleaseArgs zeroes the first n slots of buf (releasing any string/slice/Object
// references for GC) and returns buf to the pool.
func ReleaseArgs(buf *[MaxClosureArgs]Arg, n int) {
	if n > 0 {
		clear(buf[:n])
	}
	argBufPool.Put(buf)
}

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

// Arg is a single marshaled or unmarshaled Wayland argument.
//
// For string args, HasStr distinguishes an empty string "" (HasStr == true)
// from a NULL nullable string (HasStr == false).
// For FD args in incoming events, FD ownership transfers to the EventHandler.
type Arg struct {
	U64    uint64
	Str    string
	HasStr bool
	Bytes  []byte
	Obj    Object
}

func IntArg(v int32) Arg     { return Arg{U64: uint64(uint32(v))} }
func UintArg(v uint32) Arg   { return Arg{U64: uint64(v)} }
func FixedArg(v Fixed) Arg   { return Arg{U64: uint64(uint32(v))} }
func StringArg(v string) Arg { return Arg{Str: v, HasStr: true} }
func OptStringArg(v *string) Arg {
	if v == nil {
		return Arg{}
	}
	return Arg{Str: *v, HasStr: true}
}
func ObjectArg(v Object) Arg { return Arg{Obj: v} }
func NewIDArg() Arg          { return Arg{} }
func ArrayArg(v []byte) Arg  { return Arg{Bytes: v} }
func FDArg(fd int) Arg       { return Arg{U64: uint64(uint32(int32(fd)))} }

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
// Signature is the exact libwayland wl_message.signature string (including
// leading since digits and '?' nullable prefixes) and is the single source of
// truth for both wire encoding/decoding and sys wl_interface materialization.
type MsgDesc struct {
	Name         string
	Signature    string
	Types        []*InterfaceDesc
	IsDestructor bool
}

// SigSince returns the minimum interface version encoded as an optional leading
// decimal prefix in sig, or 1 if no version prefix is present.
func SigSince(sig string) uint32 {
	if len(sig) == 0 || sig[0] < '0' || sig[0] > '9' {
		return 1
	}
	var v uint32
	for i := 0; i < len(sig) && sig[i] >= '0' && sig[i] <= '9'; i++ {
		v = v*10 + uint32(sig[i]-'0')
	}
	if v == 0 {
		return 1
	}
	return v
}

// SkipSigSince strips the optional leading decimal version prefix from a
// Wayland message signature.
func SkipSigSince(sig string) string {
	i := 0
	for i < len(sig) && sig[i] >= '0' && sig[i] <= '9' {
		i++
	}
	return sig[i:]
}

// NextSigArg reads the next argument specifier from a Wayland signature
// (after SkipSigSince). Returns the single-byte type code ('i','u','f','s',
// 'o','n','a','h'), whether it was preceded by '?', and the remaining tail.
func NextSigArg(sig string) (typ byte, nullable bool, rest string, ok bool) {
	if len(sig) == 0 {
		return 0, false, "", false
	}
	if sig[0] == '?' {
		nullable = true
		sig = sig[1:]
		if len(sig) == 0 {
			return 0, false, "", false
		}
	}
	return sig[0], nullable, sig[1:], true
}

// SigArgCount returns the number of arguments encoded in sig.
func SigArgCount(sig string) int {
	sig = SkipSigSince(sig)
	n := 0
	for i := 0; i < len(sig); i++ {
		if sig[i] != '?' {
			n++
		}
	}
	return n
}

// CloseEventFDs closes any FD arguments in args according to sig.
func CloseEventFDs(sig string, args []Arg) {
	sig = SkipSigSince(sig)
	for i := 0; i < len(args); i++ {
		typ, _, rest, ok := NextSigArg(sig)
		if !ok {
			return
		}
		sig = rest
		if typ == 'h' {
			CloseFD(args[i].FD())
		}
	}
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

// CoreDisplayDesc and CoreCallbackDesc are minimal shared descriptors for
// wl_display and wl_callback so transport packages (wire, sys) have no import
// dependency on generated proto packages.
var (
	CoreCallbackDesc = InterfaceDesc{
		Name:    "wl_callback",
		Version: 1,
		IsCore:  true,
		Events: []MsgDesc{
			{Name: "done", Signature: "u", Types: []*InterfaceDesc{nil}, IsDestructor: true},
		},
	}

	CoreDisplayDesc = InterfaceDesc{
		Name:    "wl_display",
		Version: 1,
		IsCore:  true,
		Requests: []MsgDesc{
			{Name: "sync", Signature: "n", Types: []*InterfaceDesc{&CoreCallbackDesc}},
			{Name: "get_registry", Signature: "n", Types: []*InterfaceDesc{nil}},
		},
		Events: []MsgDesc{
			{Name: "error", Signature: "ous", Types: []*InterfaceDesc{nil, nil, nil}},
			{Name: "delete_id", Signature: "u", Types: []*InterfaceDesc{nil}},
		},
	}
)

// EventHandler receives decoded events for an Object.
// The args slice is only valid for the duration of the callback.
type EventHandler func(opcode uint16, args []Arg)

// Object is a lightweight value handle to a Wayland protocol object.
// A zero Object represents a NULL Wayland object argument.
type Object struct {
	conn    Transport
	iface   *InterfaceDesc
	raw     uintptr // sys backend: wl_proxy* (or wl_display*); 0 on wire backend.
	gen     uint64  // monotonic generation token to reject stale handles after ID/proxy reuse.
	id      uint32
	version uint32
}

// NewObject constructs an Object handle. Intended for Transport implementations.
// gen is a monotonic per-connection/backend generation token used to reject
// stale Object copies after numeric IDs (wire) or C wl_proxy* addresses (sys)
// are recycled.
func NewObject(conn Transport, iface *InterfaceDesc, id, version uint32, raw uintptr, gen uint64) Object {
	return Object{
		conn:    conn,
		iface:   iface,
		raw:     raw,
		gen:     gen,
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
func (o Object) Gen() uint64               { return o.gen }

// SetHandler registers a raw event handler for o.
func (o Object) SetHandler(fn EventHandler) {
	if o.conn != nil {
		o.conn.SetHandler(o, fn)
	}
}

// Marshal sends a request on o through its owning Transport.
func (o Object) Marshal(opcode uint16, newIface *InterfaceDesc, newVersion uint32, args []Arg) (Object, error) {
	if o.conn == nil {
		return Object{}, ErrDestroyed
	}
	return o.conn.Marshal(o, opcode, newIface, newVersion, args)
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

	// MaxVersion returns the maximum protocol version supported by this transport
	// for iface (on sys, clamped to the loaded libwayland-client core interface
	// version so callers can safely clamp Registry.Bind versions).
	MaxVersion(iface *InterfaceDesc) uint32

	// Marshal sends a Wayland request on obj.
	// If the request creates a new object, newIface and newVersion describe it
	// and the created Object is returned. Destructor semantics are driven by
	// MsgDesc.IsDestructor on obj's interface.
	Marshal(obj Object, opcode uint16, newIface *InterfaceDesc, newVersion uint32, args []Arg) (Object, error)

	// SetHandler registers or replaces the event callback for obj.
	SetHandler(obj Object, fn EventHandler)

	// DestroyProxy tears down local proxy state without sending a request.
	DestroyProxy(obj Object)

	// Flush writes all queued outbound requests and FDs to the compositor socket.
	Flush() error

	// TryFlush attempts a non-blocking flush of queued outbound requests and FDs,
	// returning unix.EAGAIN immediately if the socket write buffer is full.
	TryFlush() error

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
