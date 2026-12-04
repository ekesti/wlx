//go:build linux && (amd64 || arm64)

// Package sys implements a CGO_ENABLED=0 Wayland transport backed by
// libwayland-client.so via purego (dlopen/dlsym) and c0 (compile-time ABI stubs
// and callback thunks), exposing native wl_display*/wl_surface* handles for WSI.
package sys

import (
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ekesti/wlx"
	"golang.org/x/sys/unix"
)

const wlMarshalFlagDestroy = 1 << 0

var internalDisplayDesc = wlx.InterfaceDesc{
	Name:    "wl_display",
	Version: 1,
	IsCore:  true,
	Requests: []wlx.MsgDesc{
		{
			Name:       "sync",
			Signature:  "n",
			Types:      []*wlx.InterfaceDesc{nil},
			Args:       []wlx.ArgKind{wlx.ArgNewID},
			Since:      1,
			NewIDIndex: 0,
		},
		{
			Name:       "get_registry",
			Signature:  "n",
			Types:      []*wlx.InterfaceDesc{nil},
			Args:       []wlx.ArgKind{wlx.ArgNewID},
			Since:      1,
			NewIDIndex: 0,
		},
	},
}

func init() {
	wlx.RegisterBackend(wlx.BackendSys, func(opts wlx.Options) (wlx.Transport, error) {
		return Connect(opts)
	})
}

type proxyEntry struct {
	conn    *Conn
	iface   *wlx.InterfaceDesc
	version uint32
	handler wlx.EventHandler
}

var (
	proxyMu  sync.RWMutex
	proxyMap = make(map[uintptr]*proxyEntry)
)

// wlDispatcherTrampoline is invoked by libwayland-client via the c0-generated
// wlDispatcherCB callback whenever an event is dispatched on any proxy.
func wlDispatcherTrampoline(impl, target uintptr, opcode uint32, message, argsPtr uintptr) int32 {
	proxyMu.RLock()
	entry := proxyMap[target]
	var (
		conn    *Conn
		iface   *wlx.InterfaceDesc
		version uint32
		handler wlx.EventHandler
	)
	if entry != nil {
		conn = entry.conn
		iface = entry.iface
		version = entry.version
		handler = entry.handler
	}
	proxyMu.RUnlock()

	if entry == nil || iface == nil || int(opcode) >= len(iface.Events) {
		return 0
	}

	msg := &iface.Events[opcode]
	var decoded [16]wlx.Arg
	nArgs := len(msg.Args)
	if nArgs > 0 && argsPtr != 0 {
		rawArgs := unsafe.Slice((*uint64)(cptr(argsPtr)), nArgs)
		for i, kind := range msg.Args {
			v := rawArgs[i]
			switch kind {
			case wlx.ArgInt:
				decoded[i] = wlx.IntArg(int32(uint32(v)))
			case wlx.ArgUint:
				decoded[i] = wlx.UintArg(uint32(v))
			case wlx.ArgFixed:
				decoded[i] = wlx.FixedArg(wlx.Fixed(int32(uint32(v))))
			case wlx.ArgFD:
				decoded[i] = wlx.FDArg(int(int32(uint32(v))))
			case wlx.ArgString:
				p := uintptr(v)
				if p == 0 {
					decoded[i] = wlx.Arg{Kind: wlx.ArgString, HasStr: false}
				} else {
					decoded[i] = wlx.StringArg(goString(p))
				}
			case wlx.ArgArray:
				p := uintptr(v)
				var b []byte
				if p != 0 {
					arr := (*cWLArray)(cptr(p))
					if arr.size > 0 && arr.data != 0 {
						b = make([]byte, int(arr.size))
						copy(b, unsafe.Slice((*byte)(cptr(arr.data)), int(arr.size)))
					}
				}
				decoded[i] = wlx.ArrayArg(b)
			case wlx.ArgObject:
				p := uintptr(v)
				if p == 0 {
					decoded[i] = wlx.ObjectArg(wlx.Object{})
				} else {
					var objIface *wlx.InterfaceDesc
					var objVer uint32
					proxyMu.RLock()
					if pe := proxyMap[p]; pe != nil {
						objIface = pe.iface
						objVer = pe.version
					}
					proxyMu.RUnlock()
					if objIface == nil && i < len(msg.Types) {
						objIface = msg.Types[i]
					}
					if objVer == 0 {
						objVer = wlProxyGetVersion(p)
					}
					decoded[i] = wlx.ObjectArg(wlx.NewObject(conn, objIface, wlProxyGetID(p), objVer, p))
				}
			case wlx.ArgNewID:
				// Server-created proxy: libwayland-client already allocated wl_proxy*
				// before calling our dispatcher. Register it and attach our dispatcher!
				p := uintptr(v)
				var objIface *wlx.InterfaceDesc
				if i < len(msg.Types) {
					objIface = msg.Types[i]
				}
				if p != 0 {
					conn.registerProxy(p, objIface, version)
					decoded[i] = wlx.Arg{
						Kind: wlx.ArgNewID,
						U64:  uint64(wlProxyGetID(p)),
						Obj:  wlx.NewObject(conn, objIface, wlProxyGetID(p), version, p),
					}
				}
			}
		}
	}

	// wl_callback.done is a server-side destructor event; clean up local registry.
	if iface.Name == "wl_callback" && opcode == 0 {
		conn.unregisterProxy(target)
		wlProxyDestroy(target)
	}

	if handler != nil {
		handler(uint16(opcode), decoded[:nArgs])
	} else {
		wlx.CloseArgFDs(decoded[:nArgs])
	}
	return 0
}

// Conn is a libwayland-client connection implementing wlx.Transport and wlx.NativeHandles.
type Conn struct {
	mu      sync.Mutex
	display uintptr
	fd      int
	closed  bool
	owned   map[uintptr]struct{}
}

var (
	_ wlx.Transport     = (*Conn)(nil)
	_ wlx.NativeHandles = (*Conn)(nil)
)

// Connect opens a Wayland connection via libwayland-client.
func Connect(opts wlx.Options) (*Conn, error) {
	if err := ensureLibWayland(); err != nil {
		return nil, err
	}
	var namePtr *byte
	var nameBuf []byte
	if opts.Display != "" {
		nameBuf = cstring(opts.Display)
		namePtr = &nameBuf[0]
	}
	dpy := wlDisplayConnect(namePtr)
	runtime.KeepAlive(nameBuf)
	if dpy == 0 {
		return nil, fmt.Errorf("wlx/sys: wl_display_connect failed")
	}
	return newConn(dpy), nil
}

// ConnectFD wraps an already-connected Unix stream socket via wl_display_connect_to_fd.
func ConnectFD(fd int) (*Conn, error) {
	if err := ensureLibWayland(); err != nil {
		return nil, err
	}
	dpy := wlDisplayConnectToFD(int32(fd))
	if dpy == 0 {
		return nil, fmt.Errorf("wlx/sys: wl_display_connect_to_fd(%d) failed", fd)
	}
	return newConn(dpy), nil
}

func newConn(dpy uintptr) *Conn {
	return &Conn{
		display: dpy,
		fd:      int(wlDisplayGetFD(dpy)),
		owned:   make(map[uintptr]struct{}),
	}
}

func (c *Conn) BackendName() string { return "sys" }

func (c *Conn) Display() wlx.Object {
	return wlx.NewObject(c, &internalDisplayDesc, 1, 1, c.display)
}

func (c *Conn) DisplayFD() int { return c.fd }

func (c *Conn) RawDisplay() uintptr { return c.display }

func (c *Conn) RawSurface(obj wlx.Object) uintptr { return obj.RawPtr() }

func (c *Conn) registerProxy(proxy uintptr, iface *wlx.InterfaceDesc, version uint32) {
	proxyMu.Lock()
	proxyMap[proxy] = &proxyEntry{
		conn:    c,
		iface:   iface,
		version: version,
	}
	proxyMu.Unlock()

	c.mu.Lock()
	if !c.closed {
		c.owned[proxy] = struct{}{}
	}
	c.mu.Unlock()

	wlProxyAddDispatcher(proxy, wlDispatcherCBAddr(), 0, 0)
}

func (c *Conn) unregisterProxy(proxy uintptr) {
	proxyMu.Lock()
	delete(proxyMap, proxy)
	proxyMu.Unlock()

	c.mu.Lock()
	delete(c.owned, proxy)
	c.mu.Unlock()
}

func (c *Conn) Marshal(obj wlx.Object, opcode uint16, newIface *wlx.InterfaceDesc, newVersion uint32, flags wlx.MarshalFlags, args []wlx.Arg) (wlx.Object, error) {
	if c.closed || c.display == 0 {
		return wlx.Object{}, wlx.ErrDisconnected
	}
	proxy := obj.RawPtr()
	if proxy == 0 {
		return wlx.Object{}, wlx.ErrDestroyed
	}

	iface := obj.Interface()
	if iface == nil || int(opcode) >= len(iface.Requests) {
		return wlx.Object{}, fmt.Errorf("wlx/sys: invalid request opcode %d", opcode)
	}
	msg := &iface.Requests[opcode]
	if len(args) != len(msg.Args) {
		return wlx.Object{}, fmt.Errorf("wlx/sys: %s expects %d args, got %d", msg.Name, len(msg.Args), len(args))
	}

	var cNewIface uintptr
	if newIface != nil {
		var err error
		cNewIface, err = cInterfacePtr(newIface)
		if err != nil {
			return wlx.Object{}, err
		}
	}

	var rawArgs [16]uint64
	var keepBytes [][]byte
	var arrBuf [4]cWLArray
	arrIdx := 0

	for i, kind := range msg.Args {
		a := args[i]
		switch kind {
		case wlx.ArgInt, wlx.ArgUint, wlx.ArgFixed, wlx.ArgFD:
			rawArgs[i] = uint64(uint32(a.U64))
		case wlx.ArgObject:
			rawArgs[i] = uint64(a.Obj.RawPtr())
		case wlx.ArgNewID:
			rawArgs[i] = 0 // filled by libwayland-client
		case wlx.ArgString:
			if !a.HasStr {
				rawArgs[i] = 0
			} else {
				cs := cstring(a.Str)
				keepBytes = append(keepBytes, cs)
				rawArgs[i] = uint64(uintptr(unsafe.Pointer(&cs[0])))
			}
		case wlx.ArgArray:
			arr := &arrBuf[arrIdx]
			arrIdx++
			arr.size = uintptr(len(a.Bytes))
			arr.alloc = uintptr(len(a.Bytes))
			if len(a.Bytes) > 0 {
				arr.data = uintptr(unsafe.Pointer(&a.Bytes[0]))
				keepBytes = append(keepBytes, a.Bytes)
			} else {
				arr.data = 0
			}
			rawArgs[i] = uint64(uintptr(unsafe.Pointer(arr)))
		}
	}

	var argsPtr unsafe.Pointer
	if len(msg.Args) > 0 {
		argsPtr = unsafe.Pointer(&rawArgs[0])
	}

	var wlFlags uint32
	if flags&wlx.MarshalDestroy != 0 || msg.IsDestructor {
		wlFlags |= wlMarshalFlagDestroy
		c.unregisterProxy(proxy)
	}

	ver := newVersion
	if ver == 0 {
		ver = obj.Version()
		if ver == 0 {
			ver = 1
		}
	}

	newProxy := wlProxyMarshalArrayFlags(proxy, uint32(opcode), cNewIface, ver, wlFlags, argsPtr)
	runtime.KeepAlive(keepBytes)
	runtime.KeepAlive(&arrBuf)
	runtime.KeepAlive(&rawArgs)

	if newIface != nil {
		if newProxy == 0 {
			if err := c.Err(); err != nil {
				return wlx.Object{}, err
			}
			return wlx.Object{}, fmt.Errorf("wlx/sys: wl_proxy_marshal_array_flags(%s.%s) returned NULL", iface.Name, msg.Name)
		}
		c.registerProxy(newProxy, newIface, ver)
		return wlx.NewObject(c, newIface, wlProxyGetID(newProxy), ver, newProxy), nil
	}
	return wlx.Object{}, nil
}

func (c *Conn) SetHandler(obj wlx.Object, fn wlx.EventHandler) {
	proxy := obj.RawPtr()
	if proxy == 0 {
		return
	}
	proxyMu.Lock()
	if pe := proxyMap[proxy]; pe != nil {
		pe.handler = fn
	}
	proxyMu.Unlock()
}

func (c *Conn) DestroyProxy(obj wlx.Object) {
	proxy := obj.RawPtr()
	if proxy == 0 || proxy == c.display {
		return
	}
	c.unregisterProxy(proxy)
	wlProxyDestroy(proxy)
}

func (c *Conn) Flush() error {
	if c.closed || c.display == 0 {
		return wlx.ErrDisconnected
	}
	if wlDisplayFlush(c.display) < 0 {
		if err := c.Err(); err != nil {
			return err
		}
		return fmt.Errorf("wlx/sys: wl_display_flush failed")
	}
	return nil
}

func (c *Conn) Roundtrip() error {
	if c.closed || c.display == 0 {
		return wlx.ErrDisconnected
	}
	if wlDisplayRoundtrip(c.display) < 0 {
		if err := c.Err(); err != nil {
			return err
		}
		return fmt.Errorf("wlx/sys: wl_display_roundtrip failed")
	}
	return nil
}

func (c *Conn) PrepareRead() (bool, error) {
	if c.closed || c.display == 0 {
		return false, wlx.ErrDisconnected
	}
	if wlDisplayPrepareRead(c.display) == 0 {
		return true, nil
	}
	return false, c.Err()
}

func (c *Conn) ReadEvents() error {
	if c.closed || c.display == 0 {
		return wlx.ErrDisconnected
	}
	if wlDisplayReadEvents(c.display) < 0 {
		if err := c.Err(); err != nil {
			return err
		}
		return fmt.Errorf("wlx/sys: wl_display_read_events failed")
	}
	return nil
}

func (c *Conn) CancelRead() {
	if !c.closed && c.display != 0 {
		wlDisplayCancelRead(c.display)
	}
}

func (c *Conn) DispatchPending() error {
	if c.closed || c.display == 0 {
		return wlx.ErrDisconnected
	}
	if wlDisplayDispatchPending(c.display) < 0 {
		if err := c.Err(); err != nil {
			return err
		}
		return fmt.Errorf("wlx/sys: wl_display_dispatch_pending failed")
	}
	return nil
}

func (c *Conn) Err() error {
	if c.closed || c.display == 0 {
		return nil
	}
	errno := wlDisplayGetError(c.display)
	if errno == 0 {
		return nil
	}
	if unix.Errno(errno) == unix.EPROTO {
		var ifacePtr uintptr
		var objID uint32
		code := wlDisplayGetProtocolError(c.display, &ifacePtr, &objID)
		var ifaceName string
		if ifacePtr != 0 {
			ci := (*cWLInterface)(cptr(ifacePtr))
			ifaceName = goString(ci.name)
		}
		return &wlx.ProtocolError{
			ObjectID:  objID,
			Interface: ifaceName,
			Code:      code,
			Message:   "libwayland protocol error",
		}
	}
	return fmt.Errorf("wlx/sys: display error: %w", unix.Errno(errno))
}

func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	dpy := c.display
	c.display = 0
	owned := c.owned
	c.owned = nil
	c.mu.Unlock()

	proxyMu.Lock()
	for p := range owned {
		delete(proxyMap, p)
	}
	proxyMu.Unlock()

	for p := range owned {
		wlProxyDestroy(p)
	}
	if dpy != 0 {
		wlDisplayDisconnect(dpy)
	}
	return nil
}

func cstring(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func goString(p uintptr) string {
	if p == 0 {
		return ""
	}
	base := cptr(p)
	n := 0
	for *(*byte)(unsafe.Add(base, n)) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(base), n))
}
