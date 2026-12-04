//go:build linux

// Package wire implements a 100% pure-Go Wayland client wire protocol transport
// over Unix domain sockets with SCM_RIGHTS file descriptor passing.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"unsafe"

	"github.com/ekesti/wlx"
	"golang.org/x/sys/unix"
)

const (
	displayObjectID = 1
	minClientID     = 2
	maxClientID     = 0xFEFFFFFF
	minServerID     = 0xFF000000

	// Matches libwayland's MAX_FDS_OUT (src/connection.c): sending more than 28
	// FDs in a single sendmsg triggers MSG_CTRUNC in libwayland-server.
	maxFDsPerSendmsg = 28
	recvFDBufCap     = 64
	recvByteBufSize  = 16 * 1024
)

func init() {
	wlx.RegisterBackend(wlx.BackendWire, func(opts wlx.Options) (wlx.Transport, error) {
		return Connect(opts)
	})
}

type objEntry struct {
	iface   *wlx.InterfaceDesc
	version uint32
	gen     uint64
	handler wlx.EventHandler
	alive   bool
	zombie  bool
}

type queuedFD struct {
	fd       int
	msgStart uint64 // stream byte offset where this FD's message begins
}

// Conn is a pure-Go Wayland wire protocol connection implementing wlx.Transport.
type Conn struct {
	mu       sync.Mutex
	fd       int
	closed   bool
	fatalErr error

	nextGen uint64

	// Client object table: dense slice indexed by object ID (index 1 = wl_display).
	clientObjs    []objEntry
	freeClientIDs []uint32

	// Server-allocated object table (IDs >= 0xFF000000).
	serverObjs map[uint32]*objEntry

	outBytes   []byte
	outFDs     []queuedFD
	outSentPos uint64

	inBytes []byte
	inOff   int
	inFDs   []int

	recvBuf [recvByteBufSize]byte
	recvOOB []byte

	sendIov [1]unix.Iovec
	sendMsg unix.Msghdr
	recvIov [1]unix.Iovec
	recvMsg unix.Msghdr
}

// Connect opens a Wayland connection according to the Wayland spec:
// if opts.Display is empty and WAYLAND_SOCKET is set, uses the inherited FD;
// otherwise connects to WAYLAND_DISPLAY (or "wayland-0") under XDG_RUNTIME_DIR.
func Connect(opts wlx.Options) (*Conn, error) {
	if opts.Display == "" {
		if raw := os.Getenv("WAYLAND_SOCKET"); raw != "" {
			fd, err := strconv.Atoi(raw)
			if err != nil || fd < 0 {
				return nil, fmt.Errorf("wlx/wire: invalid WAYLAND_SOCKET %q", raw)
			}
			unix.CloseOnExec(fd)
			_ = os.Unsetenv("WAYLAND_SOCKET")
			return ConnectFD(fd)
		}
	}

	display := opts.Display
	if display == "" {
		display = os.Getenv("WAYLAND_DISPLAY")
	}
	if display == "" {
		display = "wayland-0"
	}

	sockPath := display
	if !filepath.IsAbs(display) {
		runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
		if runtimeDir == "" {
			return nil, fmt.Errorf("wlx/wire: XDG_RUNTIME_DIR is not set")
		}
		sockPath = filepath.Join(runtimeDir, display)
	}

	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("wlx/wire: socket: %w", err)
	}
	if err := unix.Connect(fd, &unix.SockaddrUnix{Name: sockPath}); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/wire: connect %s: %w", sockPath, err)
	}
	return ConnectFD(fd)
}

// ConnectFD wraps an already-connected Unix stream socket file descriptor.
// Ownership of fd transfers to the returned Conn.
func ConnectFD(fd int) (*Conn, error) {
	if fd < 0 {
		return nil, fmt.Errorf("wlx/wire: invalid fd %d", fd)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wlx/wire: set nonblock: %w", err)
	}

	c := &Conn{
		fd:         fd,
		nextGen:    1,
		clientObjs: make([]objEntry, 2, 64),
		serverObjs: make(map[uint32]*objEntry),
		outBytes:   make([]byte, 0, 4096),
		inBytes:    make([]byte, 0, 4096),
		recvOOB:    make([]byte, unix.CmsgSpace(recvFDBufCap*4)),
	}
	c.clientObjs[displayObjectID] = objEntry{
		iface:   &wlx.CoreDisplayDesc,
		version: 1,
		gen:     1,
		alive:   true,
	}
	return c, nil
}

func (c *Conn) BackendName() string { return "wire" }

func (c *Conn) Display() wlx.Object {
	return wlx.NewObject(c, &wlx.CoreDisplayDesc, displayObjectID, 1, 0, 1)
}

func (c *Conn) DisplayFD() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fd
}

func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fatalErr
}

func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	fd := c.fd
	c.fd = -1
	for _, q := range c.outFDs {
		_ = unix.Close(q.fd)
	}
	c.outFDs = nil
	for _, f := range c.inFDs {
		_ = unix.Close(f)
	}
	c.inFDs = nil
	c.mu.Unlock()
	if fd >= 0 {
		return unix.Close(fd)
	}
	return nil
}

func (c *Conn) nextGenLocked() uint64 {
	c.nextGen++
	return c.nextGen
}

func (c *Conn) lookupLocked(id uint32) *objEntry {
	if id >= minServerID {
		return c.serverObjs[id]
	}
	if id == 0 || int(id) >= len(c.clientObjs) {
		return nil
	}
	e := &c.clientObjs[id]
	if !e.alive && !e.zombie {
		return nil
	}
	return e
}

func (c *Conn) stateErrLocked() error {
	if c.closed {
		return wlx.ErrDisconnected
	}
	return c.fatalErr
}

// liveEntryLocked verifies that obj belongs to c and refers to a currently
// live object with a matching generation token (catching stale copies even
// after numeric Wayland IDs are recycled).
func (c *Conn) liveEntryLocked(obj wlx.Object) *objEntry {
	if obj.Conn() != c {
		return nil
	}
	e := c.lookupLocked(obj.ID())
	if e == nil || !e.alive || e.gen != obj.Gen() {
		return nil
	}
	return e
}

func (c *Conn) allocClientIDLocked(iface *wlx.InterfaceDesc, version uint32) (uint32, uint64, error) {
	var id uint32
	if n := len(c.freeClientIDs); n > 0 {
		id = c.freeClientIDs[n-1]
		c.freeClientIDs = c.freeClientIDs[:n-1]
	} else {
		if uint64(len(c.clientObjs)) > maxClientID {
			return 0, 0, fmt.Errorf("wlx/wire: client object ID space exhausted")
		}
		id = uint32(len(c.clientObjs))
		c.clientObjs = append(c.clientObjs, objEntry{})
	}
	gen := c.nextGenLocked()
	c.clientObjs[id] = objEntry{
		iface:   iface,
		version: version,
		gen:     gen,
		alive:   true,
	}
	return id, gen, nil
}

func (c *Conn) markZombieLocked(id uint32) {
	if id == displayObjectID || id == 0 {
		return
	}
	if e := c.lookupLocked(id); e != nil {
		e.alive = false
		e.zombie = true
		e.handler = nil
	}
}

func (c *Conn) deleteIDLocked(id uint32) {
	if id >= minServerID {
		delete(c.serverObjs, id)
		return
	}
	if id >= minClientID && int(id) < len(c.clientObjs) {
		e := &c.clientObjs[id]
		if !e.alive && !e.zombie {
			return // Guard against duplicate wl_display.delete_id corrupting freeClientIDs.
		}
		*e = objEntry{}
		c.freeClientIDs = append(c.freeClientIDs, id)
	}
}

func (c *Conn) popInFDLocked() (int, bool) {
	if len(c.inFDs) == 0 {
		return -1, false
	}
	fd := c.inFDs[0]
	copy(c.inFDs, c.inFDs[1:])
	c.inFDs = c.inFDs[:len(c.inFDs)-1]
	return fd, true
}

// Marshal encodes and queues a Wayland request on obj.
func (c *Conn) Marshal(obj wlx.Object, opcode uint16, newIface *wlx.InterfaceDesc, newVersion uint32, args []wlx.Arg) (wlx.Object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.stateErrLocked(); err != nil {
		return wlx.Object{}, err
	}

	e := c.liveEntryLocked(obj)
	if e == nil {
		return wlx.Object{}, wlx.ErrDestroyed
	}
	iface := e.iface
	if iface == nil || int(opcode) >= len(iface.Requests) {
		name := "<nil>"
		if iface != nil {
			name = iface.Name
		}
		return wlx.Object{}, fmt.Errorf("wlx/wire: invalid request opcode %d on %s", opcode, name)
	}
	msg := &iface.Requests[opcode]

	var newID uint32
	var newGen uint64
	if newIface != nil {
		if newVersion == 0 {
			newVersion = e.version
		}
		var err error
		newID, newGen, err = c.allocClientIDLocked(newIface, newVersion)
		if err != nil {
			return wlx.Object{}, err
		}
	}

	if err := c.encodeRequestLocked(obj.ID(), opcode, msg, newID, args); err != nil {
		if newID != 0 {
			c.deleteIDLocked(newID)
		}
		return wlx.Object{}, err
	}

	if msg.IsDestructor {
		c.markZombieLocked(obj.ID())
	}

	if newID != 0 {
		return wlx.NewObject(c, newIface, newID, newVersion, 0, newGen), nil
	}
	return wlx.Object{}, nil
}

func (c *Conn) SetHandler(obj wlx.Object, fn wlx.EventHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.liveEntryLocked(obj); e != nil {
		e.handler = fn
	}
}

func (c *Conn) DestroyProxy(obj wlx.Object) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.liveEntryLocked(obj) != nil {
		c.markZombieLocked(obj.ID())
	}
}

// Flush transmits all queued outbound bytes and FDs to the compositor socket.
// If the socket write buffer is temporarily full (EAGAIN), Flush polls both
// POLLOUT and POLLIN (draining incoming socket bytes into the inbound buffer
// without dispatching callbacks) to avoid bidirectional Wayland socket deadlocks.
func (c *Conn) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.stateErrLocked(); err != nil {
		return err
	}

	var fdBatch [maxFDsPerSendmsg]int
	for len(c.outBytes) > 0 {
		var oob []byte
		fdCount := min(len(c.outFDs), maxFDsPerSendmsg)
		if fdCount > 0 {
			for i := 0; i < fdCount; i++ {
				fdBatch[i] = c.outFDs[i].fd
			}
			oob = unix.UnixRights(fdBatch[:fdCount]...)
		}
		// Pace outbound bytes to the start of the next FD batch's first message
		// so the compositor receives each <=28-FD batch together with its
		// message bytes and immediately drains its fds_in ring buffer.
		sendBytes := c.outBytes
		if len(c.outFDs) > fdCount && len(sendBytes) > 1 {
			nextMsgStart := c.outFDs[fdCount].msgStart
			limit := 1
			if nextMsgStart > c.outSentPos {
				delta := int(nextMsgStart - c.outSentPos)
				if delta > limit {
					limit = delta
				}
			}
			if limit >= len(sendBytes) {
				limit = len(sendBytes) - 1
			}
			sendBytes = sendBytes[:limit]
		}

		n, err := c.sendmsgLocked(sendBytes, oob)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				pfd := []unix.PollFd{{Fd: int32(c.fd), Events: unix.POLLOUT | unix.POLLIN}}
				c.mu.Unlock()
				_, perr := unix.Poll(pfd, -1)
				if perr == nil && pfd[0].Revents&unix.POLLIN != 0 {
					_ = c.ReadEvents()
				}
				c.mu.Lock()
				if err := c.stateErrLocked(); err != nil {
					return err
				}
				if perr != nil && !errors.Is(perr, unix.EINTR) {
					c.fatalErr = fmt.Errorf("wlx/wire: pollout: %w", perr)
					return c.fatalErr
				}
				if pfd[0].Revents&unix.POLLNVAL != 0 {
					c.fatalErr = wlx.ErrDisconnected
					return c.fatalErr
				}
				continue
			}
			c.fatalErr = fmt.Errorf("wlx/wire: sendmsg: %w", err)
			return c.fatalErr
		}
		if n == 0 {
			c.fatalErr = wlx.ErrDisconnected
			return c.fatalErr
		}

		// Linux AF_UNIX SOCK_STREAM delivers ancillary FDs with the first byte sent.
		if fdCount > 0 {
			for i := 0; i < fdCount; i++ {
				_ = unix.Close(c.outFDs[i].fd)
			}
			copy(c.outFDs, c.outFDs[fdCount:])
			c.outFDs = c.outFDs[:len(c.outFDs)-fdCount]
		}

		c.outSentPos += uint64(n)
		if n == len(c.outBytes) {
			c.outBytes = c.outBytes[:0]
		} else {
			copy(c.outBytes, c.outBytes[n:])
			c.outBytes = c.outBytes[:len(c.outBytes)-n]
		}
	}
	return nil
}

func (c *Conn) hasCompleteMessageLocked() bool {
	avail := len(c.inBytes) - c.inOff
	if avail < headerSize {
		return false
	}
	word1 := binary.LittleEndian.Uint32(c.inBytes[c.inOff+4 : c.inOff+8])
	size := int(word1 >> 16)
	// Treat malformed headers as ready so DispatchPending immediately surfaces
	// the framing error instead of letting callers block in poll().
	return size < headerSize || size%4 != 0 || avail >= size
}

func (c *Conn) PrepareRead() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.stateErrLocked(); err != nil {
		return false, err
	}
	return !c.hasCompleteMessageLocked(), nil
}

func (c *Conn) CancelRead() {}

func (c *Conn) sendmsgLocked(p, oob []byte) (int, error) {
	c.sendMsg = unix.Msghdr{}
	if len(p) > 0 {
		c.sendIov[0].Base = &p[0]
		c.sendIov[0].SetLen(len(p))
		c.sendMsg.Iov = &c.sendIov[0]
		c.sendMsg.Iovlen = 1
	}
	if len(oob) > 0 {
		c.sendMsg.Control = &oob[0]
		c.sendMsg.SetControllen(len(oob))
	}
	n, _, errno := unix.Syscall(unix.SYS_SENDMSG, uintptr(c.fd), uintptr(unsafe.Pointer(&c.sendMsg)), unix.MSG_NOSIGNAL|unix.MSG_DONTWAIT)
	runtime.KeepAlive(p)
	runtime.KeepAlive(oob)
	c.sendIov[0].Base = nil
	c.sendMsg.Control = nil
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}

func (c *Conn) recvmsgLocked() (n, oobn, flags int, err error) {
	c.recvIov[0].Base = &c.recvBuf[0]
	c.recvIov[0].SetLen(len(c.recvBuf))
	c.recvMsg = unix.Msghdr{
		Iov:     &c.recvIov[0],
		Iovlen:  1,
		Control: &c.recvOOB[0],
	}
	c.recvMsg.SetControllen(len(c.recvOOB))
	r, _, errno := unix.Syscall(unix.SYS_RECVMSG, uintptr(c.fd), uintptr(unsafe.Pointer(&c.recvMsg)), unix.MSG_CMSG_CLOEXEC|unix.MSG_DONTWAIT)
	if errno != 0 {
		return 0, 0, 0, errno
	}
	return int(r), int(c.recvMsg.Controllen), int(c.recvMsg.Flags), nil
}

// ReadEvents drains all currently available bytes and ancillary FDs from the socket.
func (c *Conn) ReadEvents() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	for {
		if err := c.stateErrLocked(); err != nil {
			return err
		}

		n, oobn, flags, err := c.recvmsgLocked()
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				return nil
			}
			c.fatalErr = fmt.Errorf("wlx/wire: recvmsg: %w", err)
			return c.fatalErr
		}
		var gotFDs []int
		if oobn > 0 {
			scms, perr := unix.ParseSocketControlMessage(c.recvOOB[:oobn])
			if perr != nil {
				c.fatalErr = fmt.Errorf("wlx/wire: parse cmsg: %w", perr)
				return c.fatalErr
			}
			for _, scm := range scms {
				if fds, rerr := unix.ParseUnixRights(&scm); rerr == nil {
					gotFDs = append(gotFDs, fds...)
				}
			}
		}
		// Close any non-truncated FDs installed by the kernel before failing on MSG_CTRUNC.
		if flags&unix.MSG_CTRUNC != 0 {
			for _, f := range gotFDs {
				_ = unix.Close(f)
			}
			c.fatalErr = fmt.Errorf("wlx/wire: ancillary control message truncated (MSG_CTRUNC)")
			return c.fatalErr
		}

		if n == 0 && len(gotFDs) == 0 {
			c.fatalErr = wlx.ErrDisconnected
			return c.fatalErr
		}

		c.inBytes = append(c.inBytes, c.recvBuf[:n]...)
		c.inFDs = append(c.inFDs, gotFDs...)
	}
}

type pendingEvent struct {
	handler wlx.EventHandler
	sig     string
	opcode  uint16
	nArgs   int
}

// nextEvent pops and decodes the next dispatchable user event from c.inBytes,
// handling wl_display core events and zombie object draining inline under c.mu.
func (c *Conn) nextEvent(argsDst []wlx.Arg) (pendingEvent, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.compactInLocked()

	for {
		if err := c.stateErrLocked(); err != nil {
			return pendingEvent{}, false, err
		}
		avail := len(c.inBytes) - c.inOff
		if avail < headerSize {
			return pendingEvent{}, false, nil
		}

		objID := binary.LittleEndian.Uint32(c.inBytes[c.inOff : c.inOff+4])
		word1 := binary.LittleEndian.Uint32(c.inBytes[c.inOff+4 : c.inOff+8])
		size := int(word1 >> 16)
		opcode := uint16(word1 & 0xFFFF)

		if size < headerSize || size%4 != 0 {
			c.fatalErr = fmt.Errorf("wlx/wire: invalid message size %d for object %d opcode %d", size, objID, opcode)
			return pendingEvent{}, false, c.fatalErr
		}
		if avail < size {
			return pendingEvent{}, false, nil
		}

		payload := c.inBytes[c.inOff+headerSize : c.inOff+size]
		c.inOff += size

		// Handle wl_display core events (ID 1) directly inside transport.
		if objID == displayObjectID {
			if err := c.handleDisplayEventLocked(opcode, payload); err != nil {
				c.fatalErr = err
				return pendingEvent{}, false, err
			}
			continue
		}

		entry := c.lookupLocked(objID)
		if entry == nil || entry.iface == nil || int(opcode) >= len(entry.iface.Events) {
			c.fatalErr = fmt.Errorf("wlx/wire: unexpected event opcode %d for object %d", opcode, objID)
			return pendingEvent{}, false, c.fatalErr
		}
		msg := &entry.iface.Events[opcode]

		// Zombie object: drop payload, drain/close carried FDs, and register any
		// server-created child new_id as a zombie so subsequent events on that
		// orphaned child are also safely drained.
		if entry.zombie {
			c.drainZombieEventLocked(entry.version, msg, payload)
			continue
		}

		nArgs, err := c.decodeEventArgsLocked(entry.version, msg, payload, argsDst)
		if err != nil {
			c.fatalErr = err
			return pendingEvent{}, false, err
		}

		handler := entry.handler
		// Server-side destructor events (e.g. wl_callback.done,
		// wp_presentation_feedback.presented/discarded) destroy the object.
		if msg.IsDestructor {
			c.markZombieLocked(objID)
		}
		return pendingEvent{
			handler: handler,
			sig:     msg.Signature,
			opcode:  opcode,
			nArgs:   nArgs,
		}, true, nil
	}
}

// DispatchPending dispatches all complete queued events without blocking on I/O.
func (c *Conn) DispatchPending() error {
	argsBuf := wlx.AcquireArgs()
	for {
		ev, ok, err := c.nextEvent(argsBuf[:])
		if err != nil {
			wlx.ReleaseArgs(argsBuf, wlx.MaxClosureArgs)
			return err
		}
		if !ok {
			wlx.ReleaseArgs(argsBuf, 0)
			return nil
		}
		if ev.handler != nil {
			ev.handler(ev.opcode, argsBuf[:ev.nArgs])
		} else {
			wlx.CloseEventFDs(ev.sig, argsBuf[:ev.nArgs])
		}
		clear(argsBuf[:ev.nArgs])
	}
}

func (c *Conn) compactInLocked() {
	if c.inOff == len(c.inBytes) {
		c.inBytes = c.inBytes[:0]
		c.inOff = 0
	} else if c.inOff >= 4096 && c.inOff*2 >= len(c.inBytes) {
		n := copy(c.inBytes, c.inBytes[c.inOff:])
		c.inBytes = c.inBytes[:n]
		c.inOff = 0
	}
}

func (c *Conn) handleDisplayEventLocked(opcode uint16, payload []byte) error {
	switch opcode {
	case 0: // wl_display.error(object_id: object, code: uint, message: string)
		if len(payload) < 12 {
			return fmt.Errorf("wlx/wire: truncated wl_display.error")
		}
		errObjID := binary.LittleEndian.Uint32(payload[0:4])
		code := binary.LittleEndian.Uint32(payload[4:8])
		strLen := int(binary.LittleEndian.Uint32(payload[8:12]))
		var msg string
		if strLen > 0 && 12+strLen <= len(payload) {
			msg = string(payload[12 : 12+strLen-1])
		}
		var ifaceName string
		if e := c.lookupLocked(errObjID); e != nil && e.iface != nil {
			ifaceName = e.iface.Name
		}
		return &wlx.ProtocolError{
			ObjectID:  errObjID,
			Interface: ifaceName,
			Code:      code,
			Message:   msg,
		}

	case 1: // wl_display.delete_id(id: uint)
		if len(payload) < 4 {
			return fmt.Errorf("wlx/wire: truncated wl_display.delete_id")
		}
		c.deleteIDLocked(binary.LittleEndian.Uint32(payload[0:4]))
		return nil

	default:
		return fmt.Errorf("wlx/wire: unknown wl_display event opcode %d", opcode)
	}
}

type roundtripWaiter struct {
	done bool
	pfd  [1]unix.PollFd
	fn   wlx.EventHandler
}

var roundtripPool = sync.Pool{
	New: func() any {
		w := &roundtripWaiter{}
		w.fn = func(opcode uint16, _ []wlx.Arg) {
			if opcode == 0 {
				w.done = true
			}
		}
		return w
	},
}

// Roundtrip sends wl_display.sync and dispatches until the server replies.
func (c *Conn) Roundtrip() error {
	args := wlx.AcquireArgs()
	args[0] = wlx.NewIDArg()
	cb, err := c.Marshal(c.Display(), 0, &wlx.CoreCallbackDesc, 1, args[:1])
	wlx.ReleaseArgs(args, 1)
	if err != nil {
		return err
	}

	w := roundtripPool.Get().(*roundtripWaiter)
	w.done = false
	c.SetHandler(cb, w.fn)

	err = c.waitRoundtrip(w)
	if !w.done {
		// Detach pooled handler before returning w to the pool on early error.
		c.SetHandler(cb, nil)
	}
	roundtripPool.Put(w)
	return err
}

func (c *Conn) waitRoundtrip(w *roundtripWaiter) error {
	if err := c.Flush(); err != nil {
		return err
	}

	for !w.done {
		if err := c.DispatchPending(); err != nil {
			return err
		}
		if w.done {
			return nil
		}
		ready, err := c.PrepareRead()
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		fd := c.DisplayFD()
		if fd < 0 {
			c.CancelRead()
			return wlx.ErrDisconnected
		}
		w.pfd[0] = unix.PollFd{Fd: int32(fd), Events: unix.POLLIN}
		for {
			_, perr := unix.Poll(w.pfd[:], -1)
			if perr == nil {
				break
			}
			if errors.Is(perr, unix.EINTR) {
				continue
			}
			c.CancelRead()
			return fmt.Errorf("wlx/wire: roundtrip poll: %w", perr)
		}
		if w.pfd[0].Revents&unix.POLLNVAL != 0 {
			c.CancelRead()
			return wlx.ErrDisconnected
		}
		if err := c.ReadEvents(); err != nil {
			return err
		}
	}
	return nil
}
