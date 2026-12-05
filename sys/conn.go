//go:build linux && (amd64 || arm64)

// Package sys implements a CGO_ENABLED=0 Wayland transport backed by
// libwayland-client.so via purego (dlopen/dlsym) and c0 (compile-time ABI stubs
// and callback thunks), exposing native wl_display*/wl_surface* handles for WSI.
package sys

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ekesti/wlx"
	"golang.org/x/sys/unix"
)

const (
	wlMarshalFlagDestroy = 1 << 0
	maxMsgSize           = 4096
	connClosedBit        = int64(1) << 62
)

func pad4(n int) int {
	return (n + 3) &^ 3
}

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

	if entry.conn.closeState.Load()&connClosedBit != 0 {
		if argsPtr != 0 && wlx.SkipSigSince(msg.Signature) != "" {
			decoded := wlx.AcquireArgs()
			nArgs := decodeCArgs(entry.conn, entry.version, msg, argsPtr, decoded[:])
			wlx.CloseEventFDs(msg.Signature, decoded[:nArgs])
			wlx.ReleaseArgs(decoded, nArgs)
		}
		if autoDestroy {
			entry.conn.proxyOpMu.Lock()
			wlProxyDestroy(target)
			entry.conn.proxyOpMu.Unlock()
		}
		return 0
	}

	if argsPtr == 0 || wlx.SkipSigSince(msg.Signature) == "" {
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
		entry.conn.proxyOpMu.Lock()
		wlProxyDestroy(target)
		entry.conn.proxyOpMu.Unlock()
	}
	return 0
}

func decodeCArgs(conn *Conn, parentVer uint32, msg *wlx.MsgDesc, argsPtr uintptr, dst []wlx.Arg) int {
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
	display      atomic.Uintptr
	closeState   atomic.Int64 // connClosedBit | active C-call refcount
	readPrepared atomic.Int32
	proxyOpMu    sync.RWMutex
	fd           int
	wakeFD       int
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
	if opts.Display != "" {
		fd, err := dialDisplaySocket(opts.Display)
		if err != nil {
			return nil, err
		}
		return ConnectFD(fd)
	}
	fd, ok, err := wlx.TakeWaylandSocket()
	if err != nil {
		return nil, fmt.Errorf("wlx/sys: %w", err)
	}
	if ok {
		return ConnectFD(fd)
	}
	dpy := wlDisplayConnect(nil)
	if dpy == 0 {
		return nil, fmt.Errorf("wlx/sys: wl_display_connect failed")
	}
	return newConn(dpy)
}

func dialDisplaySocket(display string) (int, error) {
	sockPath := display
	if !filepath.IsAbs(display) {
		runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
		if runtimeDir == "" {
			return -1, fmt.Errorf("wlx/sys: XDG_RUNTIME_DIR is not set")
		}
		sockPath = filepath.Join(runtimeDir, display)
	}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("wlx/sys: socket: %w", err)
	}
	if err := unix.Connect(fd, &unix.SockaddrUnix{Name: sockPath}); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("wlx/sys: connect %s: %w", sockPath, err)
	}
	return fd, nil
}

// ConnectFD wraps an already-connected Unix stream socket via wl_display_connect_to_fd.
// Ownership of fd transfers to the returned Conn (including on error).
// FD_CLOEXEC is enabled on fd before adopting it.
func ConnectFD(fd int) (*Conn, error) {
	if fd < 0 {
		return nil, fmt.Errorf("wlx/sys: invalid fd %d", fd)
	}
	if err := ensureLibWayland(); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/sys: set cloexec: %w", err)
	}
	dpy := wlDisplayConnectToFD(int32(fd))
	if dpy == 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/sys: wl_display_connect_to_fd(%d) failed", fd)
	}
	return newConn(dpy)
}

func newConn(dpy uintptr) (*Conn, error) {
	wakeFD, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		wlDisplayDisconnect(dpy)
		return nil, fmt.Errorf("wlx/sys: eventfd: %w", err)
	}
	c := &Conn{
		fd:     int(wlDisplayGetFD(dpy)),
		wakeFD: wakeFD,
	}
	c.display.Store(dpy)
	return c, nil
}

func (c *Conn) enterC() uintptr {
	for {
		st := c.closeState.Load()
		if st&connClosedBit != 0 {
			return 0
		}
		if c.closeState.CompareAndSwap(st, st+1) {
			return c.display.Load()
		}
	}
}

func (c *Conn) leaveC() {
	if c.closeState.Add(-1) == connClosedBit {
		c.finalizeClose()
	}
}

func (c *Conn) BackendName() string { return "sys" }

func (c *Conn) Display() wlx.Object {
	return wlx.NewObject(c, &wlx.CoreDisplayDesc, 1, 1, c.display.Load(), 1)
}

func (c *Conn) DisplayFD() int {
	if c.closeState.Load()&connClosedBit != 0 {
		return -1
	}
	return c.fd
}

func (c *Conn) MaxVersion(iface *wlx.InterfaceDesc) uint32 {
	if iface == nil {
		return 0
	}
	if iface.IsCore {
		if cVer := cInterfaceInfo(iface).version; cVer > 0 && cVer < iface.Version {
			return cVer
		}
	}
	return iface.Version
}

func (c *Conn) RawDisplay() uintptr {
	if c.closeState.Load()&connClosedBit != 0 {
		return 0
	}
	return c.display.Load()
}

func (c *Conn) RawSurface(obj wlx.Object) uintptr {
	dpy := c.enterC()
	if dpy == 0 {
		return 0
	}
	defer c.leaveC()
	if !c.isLiveObject(obj, dpy) {
		return 0
	}
	return obj.RawPtr()
}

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
	dpy := c.enterC()
	if dpy == 0 {
		return wlx.Object{}, wlx.ErrDisconnected
	}
	defer c.leaveC()

	if err := c.errWithDisplay(dpy); err != nil {
		return wlx.Object{}, err
	}

	iface := obj.Interface()
	if iface == nil || int(opcode) >= len(iface.Requests) {
		if !c.isLiveObject(obj, dpy) {
			return wlx.Object{}, wlx.ErrDestroyed
		}
		return wlx.Object{}, fmt.Errorf("wlx/sys: invalid request opcode %d", opcode)
	}
	msg := &iface.Requests[opcode]
	if msg.IsDestructor {
		c.proxyOpMu.Lock()
		defer c.proxyOpMu.Unlock()
	} else {
		c.proxyOpMu.RLock()
		defer c.proxyOpMu.RUnlock()
	}

	// Check receiver ownership & liveness (including generation token to catch
	// glibc tcache pointer-ABA reuse!) while holding proxyOpMu through the C call.
	if !c.isLiveObject(obj, dpy) {
		return wlx.Object{}, wlx.ErrDestroyed
	}
	proxy := obj.RawPtr()

	if since := wlx.SigSince(msg.Signature); since > 1 && obj.Version() < since {
		return wlx.Object{}, fmt.Errorf("%w: %s.%s requires v%d (bound v%d)", wlx.ErrUnsupported, iface.Name, msg.Name, since, obj.Version())
	}
	if iface.IsCore {
		cInfo := cInterfaceInfo(iface)
		if int32(opcode) >= cInfo.methodCount {
			return wlx.Object{}, fmt.Errorf("%w: %s.%s opcode %d exceeds loaded libwayland table (%d)", wlx.ErrUnsupported, iface.Name, msg.Name, opcode, cInfo.methodCount)
		}
	}

	var (
		sc        *sysMarshalScratch
		argsPtr   unsafe.Pointer
		keepBytes [][]byte
	)
	if len(args) > 0 {
		sc = sysScratchPool.Get().(*sysMarshalScratch)
		defer sysScratchPool.Put(sc)
	}

	msgSize := 8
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
			msgSize += 4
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
			msgSize += 4
		case 'n':
			if newIface == nil {
				return wlx.Object{}, fmt.Errorf("wlx/sys: %s requires non-nil newIface for new_id arg", msg.Name)
			}
			sc.rawArgs[i] = 0 // filled by libwayland-client
			msgSize += 4
		case 's':
			if !a.HasStr {
				if !nullable {
					return wlx.Object{}, fmt.Errorf("wlx/sys: %s arg %d: null string for non-nullable argument", msg.Name, i)
				}
				sc.rawArgs[i] = 0
				msgSize += 4
			} else {
				if strings.IndexByte(a.Str, 0) >= 0 {
					return wlx.Object{}, fmt.Errorf("wlx/sys: %s arg %d: string contains embedded NUL byte", msg.Name, i)
				}
				need := len(a.Str) + 1
				msgSize += 4 + pad4(need)
				if msgSize > maxMsgSize {
					return wlx.Object{}, fmt.Errorf("wlx/sys: %s encoded size %d exceeds %d", msg.Name, msgSize, maxMsgSize)
				}
				if strOff+need <= len(sc.strBuf) {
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
			msgSize += 4 + pad4(len(a.Bytes))
			if msgSize > maxMsgSize {
				return wlx.Object{}, fmt.Errorf("wlx/sys: %s encoded size %d exceeds %d", msg.Name, msgSize, maxMsgSize)
			}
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
		if msgSize > maxMsgSize {
			return wlx.Object{}, fmt.Errorf("wlx/sys: %s encoded size %d exceeds %d", msg.Name, msgSize, maxMsgSize)
		}
		i++
	}
	if i != len(args) {
		return wlx.Object{}, fmt.Errorf("wlx/sys: %s expects %d args, got %d", msg.Name, i, len(args))
	}

	if i > 0 {
		argsPtr = unsafe.Pointer(&sc.rawArgs[0])
	}

	ver := newVersion
	if ver == 0 {
		ver = obj.Version()
		if ver == 0 {
			ver = 1
		}
	}

	var cNewIface uintptr
	if newIface != nil {
		cNewInfo := cInterfaceInfo(newIface)
		// Only reject when the loaded libwayland-client library is older than
		// the generated Go core interface definition (typed constructors like
		// wl_surface.frame or params.create_immed legitimately inherit the
		// parent's higher version on v1 interfaces like wl_callback/wl_buffer).
		if newIface.IsCore && cNewInfo.version < newIface.Version && ver > cNewInfo.version {
			return wlx.Object{}, fmt.Errorf("%w: %s v%d exceeds loaded libwayland v%d", wlx.ErrUnsupported, newIface.Name, ver, cNewInfo.version)
		}
		cNewIface = cNewInfo.ptr
	}

	var wlFlags uint32
	if msg.IsDestructor {
		if proxy != dpy && !unregisterProxy(proxy, obj.Gen()) {
			return wlx.Object{}, wlx.ErrDestroyed
		}
		wlFlags = wlMarshalFlagDestroy
	}

	newProxy := wlProxyMarshalArrayFlags(proxy, uint32(opcode), cNewIface, ver, wlFlags, argsPtr)
	runtime.KeepAlive(keepBytes)
	runtime.KeepAlive(sc)

	if err := c.errWithDisplay(dpy); err != nil {
		if newProxy != 0 {
			wlProxyDestroy(newProxy)
		}
		return wlx.Object{}, err
	}
	if newIface != nil {
		if newProxy == 0 {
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
	dpy := c.enterC()
	if dpy == 0 {
		return
	}
	defer c.leaveC()

	proxy := obj.RawPtr()
	if proxy == 0 || obj.Conn() != c || proxy == dpy {
		return
	}
	c.proxyOpMu.Lock()
	if unregisterProxy(proxy, obj.Gen()) {
		wlProxyDestroy(proxy)
	}
	c.proxyOpMu.Unlock()
}

func (c *Conn) checkRet(dpy uintptr, op string, ret int32) error {
	if ret < 0 {
		if err := c.errWithDisplay(dpy); err != nil {
			return err
		}
		return fmt.Errorf("wlx/sys: %s failed", op)
	}
	return nil
}

func (c *Conn) Flush() error {
	return c.flush(false)
}

// TryFlush attempts a non-blocking wl_display_flush, returning unix.EAGAIN
// immediately when the Wayland socket send buffer is full.
func (c *Conn) TryFlush() error {
	return c.flush(true)
}

func (c *Conn) flush(alwaysNonBlock bool) error {
	dpy := c.enterC()
	if dpy == 0 {
		return wlx.ErrDisconnected
	}
	defer c.leaveC()

	for {
		if c.closeState.Load()&connClosedBit != 0 {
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
			// If non-blocking was requested or the caller holds an active PrepareRead,
			// return EAGAIN immediately so an event loop polls POLLOUT without blocking.
			if alwaysNonBlock || c.readPrepared.Load() > 0 {
				return unix.EAGAIN
			}
			prepared := wlDisplayPrepareRead(dpy) == 0
			events := int16(unix.POLLOUT)
			if prepared {
				events |= unix.POLLIN
			}
			pfd := [2]unix.PollFd{
				{Fd: int32(c.fd), Events: events},
				{Fd: int32(c.wakeFD), Events: unix.POLLIN},
			}
			_, perr := unix.Poll(pfd[:], -1)
			if prepared {
				if perr == nil && pfd[0].Revents&unix.POLLIN != 0 {
					_ = wlDisplayReadEvents(dpy)
				} else {
					wlDisplayCancelRead(dpy)
				}
			}
			if perr == nil && pfd[1].Revents&unix.POLLIN != 0 {
				if c.closeState.Load()&connClosedBit != 0 {
					return wlx.ErrDisconnected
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
		if err := c.errWithDisplay(dpy); err != nil {
			return err
		}
		return fmt.Errorf("wlx/sys: wl_display_flush: %w", e)
	}
}

func (c *Conn) Roundtrip() error {
	dpy := c.enterC()
	if dpy == 0 {
		return wlx.ErrDisconnected
	}
	defer c.leaveC()
	return c.checkRet(dpy, "wl_display_roundtrip", wlDisplayRoundtrip(dpy))
}

func (c *Conn) PrepareRead() (bool, error) {
	dpy := c.enterC()
	if dpy == 0 {
		return false, wlx.ErrDisconnected
	}
	if wlDisplayPrepareRead(dpy) == 0 {
		c.readPrepared.Add(1)
		// Retain the enterC() reference until ReadEvents() or CancelRead()
		// finishes or cancels this read preparation so libwayland's reader
		// barrier always unwinds cleanly even if Close() is called concurrently.
		return true, nil
	}
	err := c.errWithDisplay(dpy)
	c.leaveC()
	return false, err
}

func (c *Conn) consumeReadPrepared() bool {
	for {
		cur := c.readPrepared.Load()
		if cur <= 0 {
			return false
		}
		if c.readPrepared.CompareAndSwap(cur, cur-1) {
			return true
		}
	}
}

func (c *Conn) ReadEvents() error {
	if c.consumeReadPrepared() {
		defer c.leaveC()
		dpy := c.display.Load()
		if dpy == 0 {
			return wlx.ErrDisconnected
		}
		if err := c.checkRet(dpy, "wl_display_read_events", wlDisplayReadEvents(dpy)); err != nil {
			return err
		}
		if c.closeState.Load()&connClosedBit != 0 {
			return wlx.ErrDisconnected
		}
		return nil
	}
	dpy := c.enterC()
	if dpy == 0 {
		return wlx.ErrDisconnected
	}
	defer c.leaveC()
	return c.checkRet(dpy, "wl_display_read_events", wlDisplayReadEvents(dpy))
}

func (c *Conn) CancelRead() {
	if c.consumeReadPrepared() {
		defer c.leaveC()
		if dpy := c.display.Load(); dpy != 0 {
			wlDisplayCancelRead(dpy)
		}
		return
	}
	dpy := c.enterC()
	if dpy == 0 {
		return
	}
	defer c.leaveC()
	wlDisplayCancelRead(dpy)
}

func (c *Conn) DispatchPending() error {
	dpy := c.enterC()
	if dpy == 0 {
		return wlx.ErrDisconnected
	}
	defer c.leaveC()
	if err := c.checkRet(dpy, "wl_display_dispatch_pending", wlDisplayDispatchPending(dpy)); err != nil {
		return err
	}
	if c.closeState.Load()&connClosedBit != 0 {
		return wlx.ErrDisconnected
	}
	return nil
}

func (c *Conn) Err() error {
	dpy := c.enterC()
	if dpy == 0 {
		return nil
	}
	defer c.leaveC()
	return c.errWithDisplay(dpy)
}

func (c *Conn) errWithDisplay(dpy uintptr) error {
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

// Close marks the connection closed, wakes any blocked Flush poll, and destroys
// libwayland proxies and the display once all active C calls and callbacks unwind.
func (c *Conn) Close() error {
	for {
		st := c.closeState.Load()
		if st&connClosedBit != 0 {
			return nil
		}
		if st == 0 {
			if c.closeState.CompareAndSwap(0, connClosedBit) {
				c.finalizeClose()
				return nil
			}
			continue
		}
		// Hold a temporary reference while waking active native/poll callers so
		// finalizeClose cannot free the display or wakeFD concurrently.
		if c.closeState.CompareAndSwap(st, (st+1)|connClosedBit) {
			if c.fd >= 0 {
				_ = unix.Shutdown(c.fd, unix.SHUT_RDWR)
			}
			if c.wakeFD >= 0 {
				var one [8]byte
				one[0] = 1
				_, _ = unix.Write(c.wakeFD, one[:])
			}
			c.leaveC()
			return nil
		}
	}
}

func (c *Conn) finalizeClose() {
	dpy := c.display.Swap(0)
	if dpy == 0 {
		return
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
	if c.wakeFD >= 0 {
		_ = unix.Close(c.wakeFD)
		c.wakeFD = -1
	}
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
