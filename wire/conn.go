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
	"strconv"
	"sync"

	"github.com/ekesti/wlx"
	"golang.org/x/sys/unix"
)

const (
	displayObjectID = 1
	minClientID     = 2
	maxClientID     = 0xFEFFFFFF
	minServerID     = 0xFF000000

	maxFDsPerSendmsg = 64
	recvFDBufCap     = 64
	recvByteBufSize  = 16 * 1024
)

// Internal minimal descriptors for wl_display and wl_callback so package wire
// has zero import dependency on generated protocol packages.
var (
	internalCallbackDesc = wlx.InterfaceDesc{
		Name:    "wl_callback",
		Version: 1,
		IsCore:  true,
		Events: []wlx.MsgDesc{
			{
				Name:       "done",
				Signature:  "u",
				Types:      []*wlx.InterfaceDesc{nil},
				Args:       []wlx.ArgKind{wlx.ArgUint},
				Since:      1,
				NewIDIndex: -1,
			},
		},
	}

	internalDisplayDesc = wlx.InterfaceDesc{
		Name:    "wl_display",
		Version: 1,
		IsCore:  true,
		Requests: []wlx.MsgDesc{
			{
				Name:       "sync",
				Signature:  "n",
				Types:      []*wlx.InterfaceDesc{&internalCallbackDesc},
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
		Events: []wlx.MsgDesc{
			{
				Name:       "error",
				Signature:  "ous",
				Types:      []*wlx.InterfaceDesc{nil, nil, nil},
				Args:       []wlx.ArgKind{wlx.ArgObject, wlx.ArgUint, wlx.ArgString},
				Since:      1,
				NewIDIndex: -1,
			},
			{
				Name:       "delete_id",
				Signature:  "u",
				Types:      []*wlx.InterfaceDesc{nil},
				Args:       []wlx.ArgKind{wlx.ArgUint},
				Since:      1,
				NewIDIndex: -1,
			},
		},
	}
)

func init() {
	wlx.RegisterBackend(wlx.BackendWire, func(opts wlx.Options) (wlx.Transport, error) {
		return Connect(opts)
	})
}

type objEntry struct {
	iface   *wlx.InterfaceDesc
	version uint32
	handler wlx.EventHandler
	alive   bool
	zombie  bool
}

// Conn is a pure-Go Wayland wire protocol connection implementing wlx.Transport.
type Conn struct {
	mu     sync.Mutex
	fd     int
	closed bool

	fatalErr error

	// Client object table: dense slice indexed by object ID (index 1 = wl_display).
	clientObjs    []objEntry
	freeClientIDs []uint32

	// Server-allocated object table (IDs >= 0xFF000000).
	serverObjs map[uint32]*objEntry

	// Outbound staging buffers.
	outBytes []byte
	outFDs   []int

	// Inbound staging buffers.
	inBytes []byte
	inOff   int
	inFDs   []int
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

	var sockPath string
	if filepath.IsAbs(display) {
		sockPath = display
	} else {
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
		clientObjs: make([]objEntry, 2, 64),
		serverObjs: make(map[uint32]*objEntry),
		outBytes:   make([]byte, 0, 4096),
		inBytes:    make([]byte, 0, 4096),
	}
	c.clientObjs[displayObjectID] = objEntry{
		iface:   &internalDisplayDesc,
		version: 1,
		alive:   true,
	}
	return c, nil
}

func (c *Conn) BackendName() string { return "wire" }

func (c *Conn) Display() wlx.Object {
	return wlx.NewObject(c, &internalDisplayDesc, displayObjectID, 1, 0)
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
	for _, f := range c.outFDs {
		_ = unix.Close(f)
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

func (c *Conn) allocClientIDLocked(iface *wlx.InterfaceDesc, version uint32) (uint32, error) {
	var id uint32
	if n := len(c.freeClientIDs); n > 0 {
		id = c.freeClientIDs[n-1]
		c.freeClientIDs = c.freeClientIDs[:n-1]
	} else {
		if uint64(len(c.clientObjs)) > maxClientID {
			return 0, fmt.Errorf("wlx/wire: client object ID space exhausted")
		}
		id = uint32(len(c.clientObjs))
		c.clientObjs = append(c.clientObjs, objEntry{})
	}
	c.clientObjs[id] = objEntry{
		iface:   iface,
		version: version,
		alive:   true,
	}
	return id, nil
}

func (c *Conn) registerServerObjectLocked(id uint32, iface *wlx.InterfaceDesc, version uint32) {
	if id >= minServerID {
		c.serverObjs[id] = &objEntry{
			iface:   iface,
			version: version,
			alive:   true,
		}
		return
	}
	for int(id) >= len(c.clientObjs) {
		c.clientObjs = append(c.clientObjs, objEntry{})
	}
	c.clientObjs[id] = objEntry{
		iface:   iface,
		version: version,
		alive:   true,
	}
}

func (c *Conn) markZombieLocked(id uint32) {
	if id == displayObjectID || id == 0 {
		return
	}
	e := c.lookupLocked(id)
	if e == nil {
		return
	}
	e.alive = false
	e.zombie = true
	e.handler = nil
}

func (c *Conn) deleteIDLocked(id uint32) {
	if id >= minServerID {
		delete(c.serverObjs, id)
		return
	}
	if id >= minClientID && int(id) < len(c.clientObjs) {
		c.clientObjs[id] = objEntry{}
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
func (c *Conn) Marshal(obj wlx.Object, opcode uint16, newIface *wlx.InterfaceDesc, newVersion uint32, flags wlx.MarshalFlags, args []wlx.Arg) (wlx.Object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return wlx.Object{}, wlx.ErrDisconnected
	}
	if c.fatalErr != nil {
		return wlx.Object{}, c.fatalErr
	}

	e := c.lookupLocked(obj.ID())
	if e == nil || !e.alive {
		return wlx.Object{}, wlx.ErrDestroyed
	}

	iface := obj.Interface()
	if iface == nil {
		iface = e.iface
	}
	if iface == nil || int(opcode) >= len(iface.Requests) {
		name := "<nil>"
		if iface != nil {
			name = iface.Name
		}
		return wlx.Object{}, fmt.Errorf("wlx/wire: invalid request opcode %d on %s", opcode, name)
	}
	msg := &iface.Requests[opcode]

	var newID uint32
	if msg.NewIDIndex >= 0 {
		if newVersion == 0 {
			newVersion = e.version
		}
		var err error
		newID, err = c.allocClientIDLocked(newIface, newVersion)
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

	if flags&wlx.MarshalDestroy != 0 || msg.IsDestructor {
		c.markZombieLocked(obj.ID())
	}

	if newID != 0 {
		return wlx.NewObject(c, newIface, newID, newVersion, 0), nil
	}
	return wlx.Object{}, nil
}

func (c *Conn) SetHandler(obj wlx.Object, fn wlx.EventHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.lookupLocked(obj.ID()); e != nil && e.alive {
		e.handler = fn
	}
}

func (c *Conn) DestroyProxy(obj wlx.Object) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.markZombieLocked(obj.ID())
}

// Flush transmits all queued outbound bytes and FDs to the compositor socket.
func (c *Conn) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return wlx.ErrDisconnected
	}
	if c.fatalErr != nil {
		return c.fatalErr
	}

	for len(c.outBytes) > 0 {
		var oob []byte
		fdCount := len(c.outFDs)
		if fdCount > maxFDsPerSendmsg {
			fdCount = maxFDsPerSendmsg
		}
		if fdCount > 0 {
			oob = unix.UnixRights(c.outFDs[:fdCount]...)
		}

		n, err := unix.SendmsgN(c.fd, c.outBytes, oob, nil, unix.MSG_NOSIGNAL|unix.MSG_DONTWAIT)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				pfd := []unix.PollFd{{Fd: int32(c.fd), Events: unix.POLLOUT}}
				c.mu.Unlock()
				_, perr := unix.Poll(pfd, -1)
				c.mu.Lock()
				if c.closed {
					return wlx.ErrDisconnected
				}
				if perr != nil && !errors.Is(perr, unix.EINTR) {
					c.fatalErr = fmt.Errorf("wlx/wire: pollout: %w", perr)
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
				_ = unix.Close(c.outFDs[i])
			}
			copy(c.outFDs, c.outFDs[fdCount:])
			c.outFDs = c.outFDs[:len(c.outFDs)-fdCount]
		}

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
	return size >= headerSize && avail >= size
}

func (c *Conn) PrepareRead() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false, wlx.ErrDisconnected
	}
	if c.fatalErr != nil {
		return false, c.fatalErr
	}
	if c.hasCompleteMessageLocked() {
		return false, nil
	}
	return true, nil
}

func (c *Conn) CancelRead() {}

// ReadEvents drains all currently available bytes and ancillary FDs from the socket.
func (c *Conn) ReadEvents() error {
	var tmp [recvByteBufSize]byte
	oob := make([]byte, unix.CmsgSpace(recvFDBufCap*4))

	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return wlx.ErrDisconnected
		}
		if c.fatalErr != nil {
			err := c.fatalErr
			c.mu.Unlock()
			return err
		}
		fd := c.fd
		c.mu.Unlock()

		n, oobn, flags, _, err := unix.Recvmsg(fd, tmp[:], oob, unix.MSG_CMSG_CLOEXEC|unix.MSG_DONTWAIT)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				return nil
			}
			c.mu.Lock()
			c.fatalErr = fmt.Errorf("wlx/wire: recvmsg: %w", err)
			err = c.fatalErr
			c.mu.Unlock()
			return err
		}

		if flags&unix.MSG_CTRUNC != 0 {
			c.mu.Lock()
			c.fatalErr = fmt.Errorf("wlx/wire: ancillary control message truncated (MSG_CTRUNC)")
			err = c.fatalErr
			c.mu.Unlock()
			return err
		}

		var gotFDs []int
		if oobn > 0 {
			scms, perr := unix.ParseSocketControlMessage(oob[:oobn])
			if perr != nil {
				c.mu.Lock()
				c.fatalErr = fmt.Errorf("wlx/wire: parse cmsg: %w", perr)
				err = c.fatalErr
				c.mu.Unlock()
				return err
			}
			for _, scm := range scms {
				fds, rerr := unix.ParseUnixRights(&scm)
				if rerr != nil {
					continue
				}
				gotFDs = append(gotFDs, fds...)
			}
		}

		if n == 0 && len(gotFDs) == 0 {
			c.mu.Lock()
			c.fatalErr = wlx.ErrDisconnected
			c.mu.Unlock()
			return wlx.ErrDisconnected
		}

		c.mu.Lock()
		if c.closed {
			for _, f := range gotFDs {
				_ = unix.Close(f)
			}
			c.mu.Unlock()
			return wlx.ErrDisconnected
		}
		if n > 0 {
			c.inBytes = append(c.inBytes, tmp[:n]...)
		}
		if len(gotFDs) > 0 {
			c.inFDs = append(c.inFDs, gotFDs...)
		}
		c.mu.Unlock()
	}
}

// DispatchPending dispatches all complete queued events without blocking on I/O.
func (c *Conn) DispatchPending() error {
	for {
		var (
			handler wlx.EventHandler
			opcode  uint16
			argsBuf [16]wlx.Arg
			nArgs   int
		)

		c.mu.Lock()
		if c.fatalErr != nil {
			err := c.fatalErr
			c.mu.Unlock()
			return err
		}
		avail := len(c.inBytes) - c.inOff
		if avail < headerSize {
			c.compactInLocked()
			c.mu.Unlock()
			return nil
		}

		objID := binary.LittleEndian.Uint32(c.inBytes[c.inOff : c.inOff+4])
		word1 := binary.LittleEndian.Uint32(c.inBytes[c.inOff+4 : c.inOff+8])
		size := int(word1 >> 16)
		opcode = uint16(word1 & 0xFFFF)

		if size < headerSize || size%4 != 0 {
			c.fatalErr = fmt.Errorf("wlx/wire: invalid message size %d for object %d opcode %d", size, objID, opcode)
			err := c.fatalErr
			c.mu.Unlock()
			return err
		}
		if avail < size {
			c.compactInLocked()
			c.mu.Unlock()
			return nil
		}

		payload := c.inBytes[c.inOff+headerSize : c.inOff+size]
		c.inOff += size

		// Handle wl_display core events (ID 1) directly inside transport.
		if objID == displayObjectID {
			if err := c.handleDisplayEventLocked(opcode, payload); err != nil {
				c.fatalErr = err
				c.mu.Unlock()
				return err
			}
			c.compactInLocked()
			c.mu.Unlock()
			continue
		}

		entry := c.lookupLocked(objID)
		if entry == nil {
			// Unknown object; cannot safely drain FDs if any were attached, so stop with framing error.
			c.fatalErr = fmt.Errorf("wlx/wire: event opcode %d for unknown object %d", opcode, objID)
			err := c.fatalErr
			c.mu.Unlock()
			return err
		}

		if entry.iface == nil || int(opcode) >= len(entry.iface.Events) {
			c.fatalErr = fmt.Errorf("wlx/wire: invalid event opcode %d on object %d", opcode, objID)
			err := c.fatalErr
			c.mu.Unlock()
			return err
		}
		msg := &entry.iface.Events[opcode]

		// Zombie object: silently drop payload AND drain/close any carried FDs
		// so the ancillary FD ring stays synchronized with subsequent messages!
		if entry.zombie {
			for i := uint8(0); i < msg.FDCount; i++ {
				if fd, ok := c.popInFDLocked(); ok {
					_ = unix.Close(fd)
				}
			}
			c.compactInLocked()
			c.mu.Unlock()
			continue
		}

		var err error
		nArgs, err = c.decodeEventArgsLocked(entry.version, msg, payload, argsBuf[:])
		if err != nil {
			c.fatalErr = err
			c.mu.Unlock()
			return err
		}

		handler = entry.handler
		// wl_callback.done is a server-side destructor event; mark zombie immediately.
		if entry.iface.Name == "wl_callback" && opcode == 0 {
			c.markZombieLocked(objID)
		}
		c.compactInLocked()
		c.mu.Unlock()

		if handler != nil {
			handler(opcode, argsBuf[:nArgs])
		} else {
			wlx.CloseArgFDs(argsBuf[:nArgs])
		}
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
		id := binary.LittleEndian.Uint32(payload[0:4])
		c.deleteIDLocked(id)
		return nil

	default:
		return fmt.Errorf("wlx/wire: unknown wl_display event opcode %d", opcode)
	}
}

// Roundtrip sends wl_display.sync and dispatches until the server replies.
func (c *Conn) Roundtrip() error {
	cb, err := c.Marshal(c.Display(), 0, &internalCallbackDesc, 1, 0, []wlx.Arg{wlx.NewIDArg()})
	if err != nil {
		return err
	}
	done := false
	c.SetHandler(cb, func(opcode uint16, _ []wlx.Arg) {
		if opcode == 0 {
			done = true
		}
	})
	if err := c.Flush(); err != nil {
		return err
	}

	for !done {
		if err := c.DispatchPending(); err != nil {
			return err
		}
		if done {
			return nil
		}
		ready, err := c.PrepareRead()
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		pfd := []unix.PollFd{{Fd: int32(c.DisplayFD()), Events: unix.POLLIN}}
		for {
			_, perr := unix.Poll(pfd, -1)
			if perr == nil {
				break
			}
			if errors.Is(perr, unix.EINTR) {
				continue
			}
			c.CancelRead()
			return fmt.Errorf("wlx/wire: roundtrip poll: %w", perr)
		}
		if err := c.ReadEvents(); err != nil {
			return err
		}
	}
	return nil
}
