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

	"ekesti.dev/wlx"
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
	wlx.RegisterFDBackend(wlx.BackendSys, func(fd int) (wlx.Transport, error) {
		return connectFDBorrowed(fd)
	})
}

type proxyEntry struct {
	conn    *Conn
	iface   *wlx.InterfaceDesc
	version uint32
	gen     uint64
	handler wlx.EventHandler
	retired bool
}

var (
	proxyMu    sync.RWMutex
	proxyMap   = make(map[uintptr]*proxyEntry)
	nextSysGen atomic.Uint64
)

func ifaceHasNewIDEvent(iface *wlx.InterfaceDesc) bool {
	if iface == nil {
		return false
	}
	for i := range iface.Events {
		if strings.IndexByte(wlx.SkipSigSince(iface.Events[i].Signature), 'n') >= 0 {
			return true
		}
	}
	return false
}

func zeroArgDestructorOpcode(iface *wlx.InterfaceDesc, ver uint32) (uint16, bool) {
	if iface == nil {
		return 0, false
	}
	var cMethodCount int32
	if iface.IsCore {
		cMethodCount = cInterfaceInfo(iface).methodCount
	}
	for op := range iface.Requests {
		req := &iface.Requests[op]
		if !req.IsDestructor || wlx.SkipSigSince(req.Signature) != "" {
			continue
		}
		if since := wlx.SigSince(req.Signature); since > 1 && ver < since {
			continue
		}
		if iface.IsCore && int32(op) >= cMethodCount {
			continue
		}
		return uint16(op), true
	}
	return 0, false
}

// disposeRawCArgs closes all incoming FD ('h') arguments and destroys any
// server-created new_id ('n') proxies for an event that will not be delivered
// to a Go handler (unregistered/retired proxy, nil handler, or closed conn).
func disposeRawCArgs(conn *Conn, parentVer uint32, msg *wlx.MsgDesc, sig string, argsPtr uintptr) {
	if argsPtr == 0 {
		return
	}
	sig = wlx.SkipSigSince(sig)
	total := min(wlx.SigArgCount(sig), wlx.MaxClosureArgs)
	if total == 0 {
		return
	}
	rawArgs := unsafe.Slice((*uint64)(cptr(argsPtr)), total)
	connLive := conn != nil && conn.closeState.Load()&connClosedBit == 0
	for i := 0; i < total; i++ {
		typ, _, rest, ok := wlx.NextSigArg(sig)
		if !ok {
			return
		}
		sig = rest
		switch typ {
		case 'h':
			wlx.CloseFD(int(int32(uint32(rawArgs[i]))))
		case 'n':
			p := uintptr(rawArgs[i])
			if p == 0 {
				continue
			}
			if connLive && msg != nil && i < len(msg.Types) && msg.Types[i] != nil {
				if op, ok := zeroArgDestructorOpcode(msg.Types[i], parentVer); ok {
					wlProxyMarshalArrayFlags(p, uint32(op), 0, 0, wlMarshalFlagDestroy, nil)
					continue
				}
			}
			wlProxyDestroy(p)
		}
	}
}

// wlDispatcherTrampoline is invoked by libwayland-client via the c0-generated
// wlDispatcherCB callback whenever an event is dispatched on any proxy.
func wlDispatcherTrampoline(impl, target uintptr, opcode uint32, message, argsPtr uintptr) int32 {
	proxyMu.RLock()
	entry := proxyMap[target]
	var (
		handler wlx.EventHandler
		retired bool
	)
	if entry != nil {
		handler = entry.handler
		retired = entry.retired
	}
	proxyMu.RUnlock()

	if entry == nil || entry.iface == nil || int(opcode) >= len(entry.iface.Events) {
		// Target proxy was concurrently unregistered/destroyed after libwayland
		// unlocked display->mutex to invoke the dispatcher: still close FDs and
		// destroy any server-created new_id proxies using the C wl_message signature.
		if message != 0 && argsPtr != 0 {
			cMsg := (*cWLMessage)(cptr(message))
			disposeRawCArgs(nil, 0, nil, goString(cMsg.signature), argsPtr)
		}
		return 0
	}

	msg := &entry.iface.Events[opcode]

	// Server-side destructor events (e.g. wl_callback.done,
	// wp_presentation_feedback.presented/discarded): unregister before the
	// handler (making any DestroyProxy call inside handler a safe no-op), then
	// destroy the C proxy only after handler returns.
	autoDestroy := !retired && msg.IsDestructor && unregisterProxy(target, entry.gen)

	if retired || handler == nil || entry.conn.closeState.Load()&connClosedBit != 0 {
		if argsPtr != 0 && wlx.SkipSigSince(msg.Signature) != "" {
			disposeRawCArgs(entry.conn, entry.version, msg, msg.Signature, argsPtr)
		}
		if autoDestroy {
			entry.conn.proxyOpMu.Lock()
			wlProxyDestroy(target)
			entry.conn.proxyOpMu.Unlock()
		}
		return 0
	}

	if argsPtr == 0 || wlx.SkipSigSince(msg.Signature) == "" {
		handler(uint16(opcode), nil)
	} else {
		decoded := wlx.AcquireArgs()
		nArgs := decodeCArgs(entry.conn, entry.version, msg, argsPtr, decoded[:])
		handler(uint16(opcode), decoded[:nArgs])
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
				var retired bool
				proxyMu.RLock()
				if pe := proxyMap[p]; pe != nil && pe.conn == conn {
					if pe.retired {
						retired = true
					} else {
						objIface = pe.iface
						objVer = pe.version
						objGen = pe.gen
					}
				}
				proxyMu.RUnlock()
				if retired {
					break
				}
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
	display        atomic.Uintptr
	closeState     atomic.Int64 // connClosedBit | active C-call refcount
	readPrepared   atomic.Int32
	dispatchDepth  atomic.Int32
	proxyOpMu      sync.RWMutex
	retiredMu      sync.Mutex
	retiredProxies []uintptr
	fd             int
	wakeFD         int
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
		// wl_display_connect_to_fd takes ownership of fd and closes it even on failure.
		return nil, fmt.Errorf("wlx/sys: wl_display_connect_to_fd(%d) failed", fd)
	}
	return newConn(dpy)
}

// connectFDBorrowed implements wlx.FDOpener: takes ownership of fd on success,
// leaving fd open for caller fallback or cleanup on error.
func connectFDBorrowed(fd int) (*Conn, error) {
	if fd < 0 {
		return nil, fmt.Errorf("wlx/sys: invalid fd %d", fd)
	}
	if err := ensureLibWayland(); err != nil {
		return nil, err
	}
	dupFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("wlx/sys: dup fd: %w", err)
	}
	conn, err := ConnectFD(dupFD)
	if err != nil {
		return nil, err
	}
	_ = unix.Close(fd)
	return conn, nil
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
	ok := pe != nil && pe.conn == c && pe.gen == obj.Gen() && !pe.retired
	proxyMu.RUnlock()
	return ok
}

func unregisterProxy(proxy uintptr, gen uint64) bool {
	proxyMu.Lock()
	pe := proxyMap[proxy]
	ok := pe != nil && pe.gen == gen && !pe.retired
	if ok {
		delete(proxyMap, proxy)
	}
	proxyMu.Unlock()
	return ok
}

// retireProxy logically retires a new_id-producing proxy while leaving its
// native wl_proxy intact until libwayland's default event queue drains so any
// already-queued server-created children still pass through wlDispatcherTrampoline
// and are destroyed cleanly instead of leaking in C memory.
func (c *Conn) retireProxy(proxy uintptr, gen uint64) bool {
	proxyMu.Lock()
	pe := proxyMap[proxy]
	ok := pe != nil && pe.conn == c && pe.gen == gen && !pe.retired
	if ok {
		pe.retired = true
		pe.handler = nil
	}
	proxyMu.Unlock()
	if ok {
		c.retiredMu.Lock()
		c.retiredProxies = append(c.retiredProxies, proxy)
		c.retiredMu.Unlock()
	}
	return ok
}

func (c *Conn) reapRetiredProxies(dpy uintptr) {
	if dpy == 0 || c.dispatchDepth.Load() > 0 {
		return
	}
	c.retiredMu.Lock()
	hasRetired := len(c.retiredProxies) > 0
	c.retiredMu.Unlock()
	if !hasRetired {
		return
	}
	if wlDisplayPrepareRead(dpy) != 0 {
		return
	}
	c.reapRetiredProxiesQueueEmpty()
	wlDisplayCancelRead(dpy)
}

func (c *Conn) reapRetiredProxiesQueueEmpty() {
	c.proxyOpMu.Lock()
	c.retiredMu.Lock()
	retired := c.retiredProxies
	c.retiredProxies = nil
	c.retiredMu.Unlock()
	if len(retired) > 0 {
		proxyMu.Lock()
		for _, p := range retired {
			if pe := proxyMap[p]; pe != nil && pe.conn == c && pe.retired {
				delete(proxyMap, p)
			}
		}
		proxyMu.Unlock()
		for _, p := range retired {
			wlProxyDestroy(p)
		}
	}
	c.proxyOpMu.Unlock()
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
	typedNewID := false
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
			var p uintptr
			if a.Obj.IsZero() {
				if !nullable {
					return wlx.Object{}, fmt.Errorf("wlx/sys: %s arg %d: null object for non-nullable argument", msg.Name, i)
				}
			} else {
				if a.Obj.Conn() != c || a.Obj.RawPtr() == 0 {
					return wlx.Object{}, fmt.Errorf("%w: %s arg %d: foreign or invalid object argument", wlx.ErrDestroyed, msg.Name, i)
				}
				if !c.isLiveObject(a.Obj, dpy) {
					return wlx.Object{}, wlx.ErrDestroyed
				}
				p = a.Obj.RawPtr()
			}
			sc.rawArgs[i] = uint64(p)
			msgSize += 4
		case 'n':
			if newIface == nil {
				return wlx.Object{}, fmt.Errorf("wlx/sys: %s requires non-nil newIface for new_id arg", msg.Name)
			}
			if i < len(msg.Types) && msg.Types[i] != nil {
				typedNewID = true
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
		if newIface.IsCore && cNewInfo.version > 0 && ver > cNewInfo.version {
			if typedNewID || newVersion == 0 {
				// Typed child constructors (e.g. wl_compositor.create_region,
				// wl_shm.create_pool, wl_surface.frame) inherit the parent's
				// version even when an older libwayland-client exposes a lower
				// child wl_interface.version (e.g. wl_region v1 on 1.21-1.24).
				ver = cNewInfo.version
			} else {
				// Explicit version negotiation (e.g. wl_registry.bind) must not
				// exceed the loaded libwayland-client core interface version.
				return wlx.Object{}, fmt.Errorf("%w: %s v%d exceeds loaded libwayland v%d", wlx.ErrUnsupported, newIface.Name, ver, cNewInfo.version)
			}
		}
		cNewIface = cNewInfo.ptr
	}

	var wlFlags uint32
	if msg.IsDestructor && proxy != dpy {
		if ifaceHasNewIDEvent(iface) {
			if c.dispatchDepth.Load() == 0 && c.readPrepared.Load() == 0 && wlDisplayPrepareRead(dpy) == 0 {
				defer wlDisplayCancelRead(dpy)
				if !unregisterProxy(proxy, obj.Gen()) {
					return wlx.Object{}, wlx.ErrDestroyed
				}
				wlFlags = wlMarshalFlagDestroy
			} else {
				if !c.retireProxy(proxy, obj.Gen()) {
					return wlx.Object{}, wlx.ErrDestroyed
				}
				wlFlags = 0
			}
		} else {
			if !unregisterProxy(proxy, obj.Gen()) {
				return wlx.Object{}, wlx.ErrDestroyed
			}
			wlFlags = wlMarshalFlagDestroy
		}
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
	if pe := proxyMap[proxy]; pe != nil && pe.conn == c && pe.gen == obj.Gen() && !pe.retired {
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
	if ifaceHasNewIDEvent(obj.Interface()) {
		if c.dispatchDepth.Load() == 0 && c.readPrepared.Load() == 0 && wlDisplayPrepareRead(dpy) == 0 {
			if unregisterProxy(proxy, obj.Gen()) {
				wlProxyDestroy(proxy)
			}
			wlDisplayCancelRead(dpy)
		} else {
			c.retireProxy(proxy, obj.Gen())
		}
	} else if unregisterProxy(proxy, obj.Gen()) {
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
	c.dispatchDepth.Add(1)
	ret := wlDisplayRoundtrip(dpy)
	if c.dispatchDepth.Add(-1) == 0 {
		c.reapRetiredProxies(dpy)
	}
	return c.checkRet(dpy, "wl_display_roundtrip", ret)
}

func (c *Conn) PrepareRead() (bool, error) {
	dpy := c.enterC()
	if dpy == 0 {
		return false, wlx.ErrDisconnected
	}
	if wlDisplayPrepareRead(dpy) == 0 {
		if c.dispatchDepth.Load() == 0 {
			c.reapRetiredProxiesQueueEmpty()
		}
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
	if !c.consumeReadPrepared() {
		if c.closeState.Load()&connClosedBit != 0 {
			return wlx.ErrDisconnected
		}
		return errors.New("wlx/sys: ReadEvents called without PrepareRead")
	}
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

func (c *Conn) CancelRead() {
	if !c.consumeReadPrepared() {
		return
	}
	defer c.leaveC()
	if dpy := c.display.Load(); dpy != 0 {
		wlDisplayCancelRead(dpy)
	}
}

func (c *Conn) DispatchPending() error {
	dpy := c.enterC()
	if dpy == 0 {
		return wlx.ErrDisconnected
	}
	defer c.leaveC()
	c.dispatchDepth.Add(1)
	ret := wlDisplayDispatchPending(dpy)
	if c.dispatchDepth.Add(-1) == 0 {
		c.reapRetiredProxies(dpy)
	}
	if err := c.checkRet(dpy, "wl_display_dispatch_pending", ret); err != nil {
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
	dpy := c.display.Load()
	if dpy == 0 {
		return
	}

	// Drain any closures already queued in libwayland's default queue while
	// connClosedBit is set so wlDispatcherTrampoline closes queued FDs and
	// destroys any already-allocated server-created new_id proxies without
	// invoking user callbacks.
	if wlDisplayGetError(dpy) == 0 {
		_ = wlDisplayDispatchPending(dpy)
	}
	if !c.display.CompareAndSwap(dpy, 0) {
		return
	}

	c.retiredMu.Lock()
	c.retiredProxies = nil
	c.retiredMu.Unlock()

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
