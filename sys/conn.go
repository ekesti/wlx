//go:build linux && (amd64 || arm64)

// Package sys implements a CGO_ENABLED=0 Wayland transport backed by
// libwayland-client.so via purego (dlopen/dlsym) and c0 (compile-time ABI stubs
// and callback thunks), exposing native wl_display*/wl_surface* handles for WSI.
package sys

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ekesti/wlx"
	"golang.org/x/sys/unix"
)

const wlMarshalFlagDestroy = 1 << 0

type sysMarshalScratch struct {
	rawArgs [wlx.MaxClosureArgs]uint64
	arrBuf  [wlx.MaxClosureArgs]cWLArray
	strBuf  [512]byte
}

var sysScratchPool = sync.Pool{
	New: func() any { return new(sysMarshalScratch) },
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
	gen     uint64
	handler wlx.EventHandler
}

var (
	proxyMu    sync.RWMutex
	proxyMap   = make(map[uintptr]*proxyEntry)
	nextSysGen atomic.Uint64
)

// wlDispatcherTrampoline is invoked by libwayland-client via the c0-generated
// wlDispatcherCB callback whenever an event is dispatched on any proxy.
func wlDispatcherTrampoline(impl, target uintptr, opcode uint32, message, argsPtr uintptr) int32 {
	proxyMu.RLock()
	entry := proxyMap[target]
	var handler wlx.EventHandler
	if entry != nil {
		handler = entry.handler
	}
	proxyMu.RUnlock()

	if entry == nil || entry.iface == nil || int(opcode) >= len(entry.iface.Events) {
		return 0
	}

	msg := &entry.iface.Events[opcode]

	// Server-side destructor events (e.g. wl_callback.done,
	// wp_presentation_feedback.presented/discarded): unregister before the
	// handler (making any DestroyProxy call inside handler a safe no-op), then
	// destroy the C proxy only after handler returns.
	autoDestroy := msg.IsDestructor && unregisterProxy(target, entry.gen)

	if argsPtr == 0 || msg.Signature == "" {
		if handler != nil {
			handler(uint16(opcode), nil)
		}
	} else {
		decoded := wlx.AcquireArgs()
		nArgs := decodeCArgs(entry.conn, entry.version, msg, argsPtr, decoded[:])
		if handler != nil {
			handler(uint16(opcode), decoded[:nArgs])
		} else {
			wlx.CloseEventFDs(msg.Signature, decoded[:nArgs])
		}
		wlx.ReleaseArgs(decoded, nArgs)
	}
	if autoDestroy {
		wlProxyDestroy(target)
	}
	return 0
}

func decodeCArgs(conn *Conn, parentVer uint32, msg *wlx.MsgDesc, argsPtr uintptr, dst []wlx.Arg) int {
	if argsPtr == 0 {
		return 0
	}
	total := min(wlx.SigArgCount(msg.Signature), len(dst))
	if total == 0 {
		return 0
	}
	sig := wlx.SkipSigSince(msg.Signature)
	rawArgs := unsafe.Slice((*uint64)(cptr(argsPtr)), total)
	nArgs := 0
	for i := 0; i < total; i++ {
		typ, _, rest, ok := wlx.NextSigArg(sig)
		if !ok {
			break
		}
		sig = rest
		v := rawArgs[i]
		switch typ {
		case 'i', 'u', 'f', 'h':
			dst[i] = wlx.Arg{U64: uint64(uint32(v))}
		case 's':
			if p := uintptr(v); p != 0 {
				dst[i] = wlx.StringArg(goString(p))
			}
		case 'a':
			var b []byte
			if p := uintptr(v); p != 0 {
				arr := (*cWLArray)(cptr(p))
				if arr.size > 0 && arr.data != 0 {
					b = make([]byte, int(arr.size))
					copy(b, unsafe.Slice((*byte)(cptr(arr.data)), int(arr.size)))
				}
			}
			dst[i] = wlx.ArrayArg(b)
		case 'o':
			if p := uintptr(v); p != 0 {
				var objIface *wlx.InterfaceDesc
				var objVer uint32
				var objGen uint64
				proxyMu.RLock()
				if pe := proxyMap[p]; pe != nil {
					objIface = pe.iface
					objVer = pe.version
					objGen = pe.gen
				}
				proxyMu.RUnlock()
				if p == conn.display.Load() {
					objGen = 1
				}
				if objIface == nil && i < len(msg.Types) {
					objIface = msg.Types[i]
				}
				if objVer == 0 {
					objVer = wlProxyGetVersion(p)
				}
				dst[i] = wlx.ObjectArg(wlx.NewObject(conn, objIface, wlProxyGetID(p), objVer, p, objGen))
			}
		case 'n':
			// Server-created proxy: libwayland-client already allocated wl_proxy*
			// before calling our dispatcher. Register it and attach our dispatcher.
			if p := uintptr(v); p != 0 {
				var objIface *wlx.InterfaceDesc
				if i < len(msg.Types) {
					objIface = msg.Types[i]
				}
				objGen := conn.registerProxy(p, objIface, parentVer)
				id := wlProxyGetID(p)
				dst[i] = wlx.Arg{
					U64: uint64(id),
					Obj: wlx.NewObject(conn, objIface, id, parentVer, p, objGen),
				}
			}
		}
		nArgs++
	}
	return nArgs
}

// Conn is a libwayland-client connection implementing wlx.Transport and wlx.NativeHandles.
type Conn struct {
	display atomic.Uintptr
	fd      int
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
	c := &Conn{fd: int(wlDisplayGetFD(dpy))}
	c.display.Store(dpy)
	return c
}

func (c *Conn) BackendName() string { return "sys" }

func (c *Conn) Display() wlx.Object {
	return wlx.NewObject(c, &wlx.CoreDisplayDesc, 1, 1, c.display.Load(), 1)
}

func (c *Conn) DisplayFD() int                    { return c.fd }
func (c *Conn) RawDisplay() uintptr               { return c.display.Load() }
func (c *Conn) RawSurface(obj wlx.Object) uintptr { return obj.RawPtr() }

func (c *Conn) registerProxy(proxy uintptr, iface *wlx.InterfaceDesc, version uint32) uint64 {
	gen := nextSysGen.Add(1) + 1 // reserve 1 for wl_display
	proxyMu.Lock()
	proxyMap[proxy] = &proxyEntry{
		conn:    c,
		iface:   iface,
		version: version,
		gen:     gen,
	}
	proxyMu.Unlock()
	wlProxyAddDispatcher(proxy, wlDispatcherCBAddr(), 0, 0)
	return gen
}

func (c *Conn) isLiveObject(obj wlx.Object, dpy uintptr) bool {
	if obj.Conn() != c {
		return false
	}
	p := obj.RawPtr()
	if p == 0 {
		return false
	}
	if p == dpy {
		return obj.Gen() == 1
	}
	proxyMu.RLock()
	pe := proxyMap[p]
	ok := pe != nil && pe.conn == c && pe.gen == obj.Gen()
	proxyMu.RUnlock()
	return ok
}

func unregisterProxy(proxy uintptr, gen uint64) bool {
	proxyMu.Lock()
	pe := proxyMap[proxy]
	ok := pe != nil && pe.gen == gen
	if ok {
		delete(proxyMap, proxy)
	}
	proxyMu.Unlock()
	return ok
}

func (c *Conn) Marshal(obj wlx.Object, opcode uint16, newIface *wlx.InterfaceDesc, newVersion uint32, args []wlx.Arg) (wlx.Object, error) {
	dpy := c.display.Load()
	if dpy == 0 {
		return wlx.Object{}, wlx.ErrDisconnected
	}
	// Check receiver ownership & liveness (including generation token to catch
	// glibc tcache pointer-ABA reuse!) before encoding args.
	if !c.isLiveObject(obj, dpy) {
		return wlx.Object{}, wlx.ErrDestroyed
	}
	proxy := obj.RawPtr()

	iface := obj.Interface()
	if iface == nil || int(opcode) >= len(iface.Requests) {
		return wlx.Object{}, fmt.Errorf("wlx/sys: invalid request opcode %d", opcode)
	}
	msg := &iface.Requests[opcode]

	var (
		sc        *sysMarshalScratch
		argsPtr   unsafe.Pointer
		keepBytes [][]byte
	)
	if len(args) > 0 {
		sc = sysScratchPool.Get().(*sysMarshalScratch)
		defer sysScratchPool.Put(sc)
	}

	arrIdx := 0
	strOff := 0
	sig := wlx.SkipSigSince(msg.Signature)
	i := 0
	for {
		typ, nullable, rest, ok := wlx.NextSigArg(sig)
		if !ok {
			break
		}
		sig = rest
		if i >= wlx.MaxClosureArgs {
			return wlx.Object{}, fmt.Errorf("wlx/sys: %s exceeds %d args", msg.Name, wlx.MaxClosureArgs)
		}
		if i >= len(args) {
			return wlx.Object{}, fmt.Errorf("wlx/sys: %s missing arg %d", msg.Name, i)
		}
		a := args[i]
		switch typ {
		case 'i', 'u', 'f':
			sc.rawArgs[i] = uint64(uint32(a.U64))
		case 'h':
			if a.FD() < 0 {
				return wlx.Object{}, fmt.Errorf("wlx/sys: %s arg %d: invalid fd %d", msg.Name, i, a.FD())
			}
			sc.rawArgs[i] = uint64(uint32(a.U64))
		case 'o':
			p := a.Obj.RawPtr()
			if p == 0 {
				if !nullable {
					return wlx.Object{}, fmt.Errorf("wlx/sys: %s arg %d: null object for non-nullable argument", msg.Name, i)
				}
			} else if !c.isLiveObject(a.Obj, dpy) {
				return wlx.Object{}, wlx.ErrDestroyed
			}
			sc.rawArgs[i] = uint64(p)
		case 'n':
			if newIface == nil {
				return wlx.Object{}, fmt.Errorf("wlx/sys: %s requires non-nil newIface for new_id arg", msg.Name)
			}
			sc.rawArgs[i] = 0 // filled by libwayland-client
		case 's':
			if !a.HasStr {
				if !nullable {
					return wlx.Object{}, fmt.Errorf("wlx/sys: %s arg %d: null string for non-nullable argument", msg.Name, i)
				}
				sc.rawArgs[i] = 0
			} else {
				if strings.IndexByte(a.Str, 0) >= 0 {
					return wlx.Object{}, fmt.Errorf("wlx/sys: %s arg %d: string contains embedded NUL byte", msg.Name, i)
				}
				if need := len(a.Str) + 1; strOff+need <= len(sc.strBuf) {
					dst := sc.strBuf[strOff : strOff+need]
					copy(dst, a.Str)
					dst[len(a.Str)] = 0
					sc.rawArgs[i] = uint64(uintptr(unsafe.Pointer(&dst[0])))
					strOff += need
				} else {
					cs := cstring(a.Str)
					keepBytes = append(keepBytes, cs)
					sc.rawArgs[i] = uint64(uintptr(unsafe.Pointer(&cs[0])))
				}
			}
		case 'a':
			arr := &sc.arrBuf[arrIdx]
			arrIdx++
			arr.size = uintptr(len(a.Bytes))
			arr.alloc = uintptr(len(a.Bytes))
			if len(a.Bytes) > 0 {
				arr.data = uintptr(unsafe.Pointer(&a.Bytes[0]))
				keepBytes = append(keepBytes, a.Bytes)
			} else {
				arr.data = 0
			}
			sc.rawArgs[i] = uint64(uintptr(unsafe.Pointer(arr)))
		}
		i++
	}
	if i != len(args) {
		return wlx.Object{}, fmt.Errorf("wlx/sys: %s expects %d args, got %d", msg.Name, i, len(args))
	}

	if i > 0 {
		argsPtr = unsafe.Pointer(&sc.rawArgs[0])
	}

	var wlFlags uint32
	if msg.IsDestructor {
		if proxy != dpy && !unregisterProxy(proxy, obj.Gen()) {
			return wlx.Object{}, wlx.ErrDestroyed
		}
		wlFlags = wlMarshalFlagDestroy
	}

	ver := newVersion
	if ver == 0 {
		ver = obj.Version()
		if ver == 0 {
			ver = 1
		}
	}

	cNewIface := cInterfacePtr(newIface)
	newProxy := wlProxyMarshalArrayFlags(proxy, uint32(opcode), cNewIface, ver, wlFlags, argsPtr)
	runtime.KeepAlive(keepBytes)
	runtime.KeepAlive(sc)

	if newIface != nil {
		if newProxy == 0 {
			if err := c.Err(); err != nil {
				return wlx.Object{}, err
			}
			return wlx.Object{}, fmt.Errorf("wlx/sys: wl_proxy_marshal_array_flags(%s.%s) returned NULL", iface.Name, msg.Name)
		}
		newGen := c.registerProxy(newProxy, newIface, ver)
		return wlx.NewObject(c, newIface, wlProxyGetID(newProxy), ver, newProxy, newGen), nil
	}
	return wlx.Object{}, nil
}

func (c *Conn) SetHandler(obj wlx.Object, fn wlx.EventHandler) {
	proxy := obj.RawPtr()
	if proxy == 0 || obj.Conn() != c {
		return
	}
	proxyMu.Lock()
	if pe := proxyMap[proxy]; pe != nil && pe.conn == c && pe.gen == obj.Gen() {
		pe.handler = fn
	}
	proxyMu.Unlock()
}

func (c *Conn) DestroyProxy(obj wlx.Object) {
	proxy := obj.RawPtr()
	if proxy == 0 || obj.Conn() != c || proxy == c.display.Load() {
		return
	}
	if unregisterProxy(proxy, obj.Gen()) {
		wlProxyDestroy(proxy)
	}
}

func (c *Conn) checkRet(op string, ret int32) error {
	if ret < 0 {
		if err := c.Err(); err != nil {
			return err
		}
		return fmt.Errorf("wlx/sys: %s failed", op)
	}
	return nil
}

func (c *Conn) Flush() error {
	for {
		dpy := c.display.Load()
		if dpy == 0 {
			return wlx.ErrDisconnected
		}
		ret, errno := wlDisplayFlush(dpy)
		if ret >= 0 {
			return nil
		}
		e := unix.Errno(errno)
		if e == unix.EINTR {
			continue
		}
		if e == unix.EAGAIN || e == unix.EWOULDBLOCK {
			// If we can prepare a read without pending events, poll POLLOUT|POLLIN
			// and drain incoming bytes into libwayland's buffer to prevent
			// bidirectional Unix socket deadlocks.
			prepared := wlDisplayPrepareRead(dpy) == 0
			events := int16(unix.POLLOUT)
			if prepared {
				events |= unix.POLLIN
			}
			pfd := []unix.PollFd{{Fd: int32(c.fd), Events: events}}
			_, perr := unix.Poll(pfd, -1)
			if prepared {
				if perr == nil && pfd[0].Revents&unix.POLLIN != 0 {
					_ = wlDisplayReadEvents(dpy)
				} else {
					wlDisplayCancelRead(dpy)
				}
			}
			if perr != nil && !errors.Is(perr, unix.EINTR) {
				return fmt.Errorf("wlx/sys: flush pollout: %w", perr)
			}
			if pfd[0].Revents&unix.POLLNVAL != 0 {
				return wlx.ErrDisconnected
			}
			continue
		}
		if err := c.Err(); err != nil {
			return err
		}
		return fmt.Errorf("wlx/sys: wl_display_flush: %w", e)
	}
}

func (c *Conn) Roundtrip() error {
	dpy := c.display.Load()
	if dpy == 0 {
		return wlx.ErrDisconnected
	}
	return c.checkRet("wl_display_roundtrip", wlDisplayRoundtrip(dpy))
}

func (c *Conn) PrepareRead() (bool, error) {
	dpy := c.display.Load()
	if dpy == 0 {
		return false, wlx.ErrDisconnected
	}
	if wlDisplayPrepareRead(dpy) == 0 {
		return true, nil
	}
	return false, c.Err()
}

func (c *Conn) ReadEvents() error {
	dpy := c.display.Load()
	if dpy == 0 {
		return wlx.ErrDisconnected
	}
	return c.checkRet("wl_display_read_events", wlDisplayReadEvents(dpy))
}

func (c *Conn) CancelRead() {
	if dpy := c.display.Load(); dpy != 0 {
		wlDisplayCancelRead(dpy)
	}
}

func (c *Conn) DispatchPending() error {
	dpy := c.display.Load()
	if dpy == 0 {
		return wlx.ErrDisconnected
	}
	return c.checkRet("wl_display_dispatch_pending", wlDisplayDispatchPending(dpy))
}

func (c *Conn) Err() error {
	dpy := c.display.Load()
	if dpy == 0 {
		return nil
	}
	errno := wlDisplayGetError(dpy)
	if errno == 0 {
		return nil
	}
	if unix.Errno(errno) == unix.EPROTO {
		var ifacePtr uintptr
		var objID uint32
		code := wlDisplayGetProtocolError(dpy, &ifacePtr, &objID)
		var ifaceName string
		if ifacePtr != 0 {
			ifaceName = goString((*cWLInterface)(cptr(ifacePtr)).name)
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
	dpy := c.display.Swap(0)
	if dpy == 0 {
		return nil
	}

	var owned []uintptr
	proxyMu.Lock()
	for p, pe := range proxyMap {
		if pe.conn == c {
			owned = append(owned, p)
			delete(proxyMap, p)
		}
	}
	proxyMu.Unlock()

	for _, p := range owned {
		wlProxyDestroy(p)
	}
	wlDisplayDisconnect(dpy)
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
