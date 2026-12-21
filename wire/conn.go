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
	"sync"
	"sync/atomic"
	"unsafe"

	"ekesti.dev/wlx"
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

	// Bounds for a single readEventsLocked pass and total queued inbound data
	// so a peer flood cannot starve Close/DispatchPending or exhaust memory/FDs.
	maxReadPassBytes = 256 * 1024
	maxReadPassIters = 64
	maxInBytes       = 16 * 1024 * 1024
	maxInFDs         = 4096

	// Bounded FIFO tombstone retention for destroyed server-allocated IDs
	// (>= 0xFF000000). Wayland servers never send wl_display.delete_id for
	// server IDs; keeping at most maxServerZombies retired entries drains
	// in-flight events for recently destroyed offers while preventing unbounded
	// growth of serverObjs over long-lived sessions.
	maxServerZombies = 256
)

func init() {
	wlx.RegisterBackend(wlx.BackendWire, func(opts wlx.Options) (wlx.Transport, error) {
		return Connect(opts)
	})
	wlx.RegisterFDBackend(wlx.BackendWire, func(fd int) (wlx.Transport, error) {
		return connectFD(fd, false)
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

type serverZombieRef struct {
	id  uint32
	gen uint64
}

type queuedFD struct {
	fd       int
	msgStart uint64 // stream byte offset where this FD's message begins
}

// Conn is a pure-Go Wayland wire protocol connection implementing wlx.Transport.
type Conn struct {
	mu           sync.Mutex
	dispatchCond *sync.Cond
	fd           int
	closeFD      int // eventfd written once on Close(), never drained (level-triggered for all waiters)
	rtWakeFD     int // eventfd for concurrent Roundtrip completion wakeups
	ioRefs       int
	readPrepared int
	rtPollers    atomic.Int32
	closed       bool
	fatalErr     error
	peerEOF      error

	dispatchOwner uint64 // goroutine ID currently owning application event dispatch
	dispatchDepth int    // nested DispatchPending depth on dispatchOwner

	nextGen uint64

	// Client object table: dense slice indexed by object ID (index 1 = wl_display).
	clientObjs    []objEntry
	freeClientIDs []uint32

	// Server-allocated object table (IDs >= 0xFF000000).
	// Live entries stay in serverObjs until destroyed. Retired entries remain as
	// bounded FIFO zombie tombstones (capped by maxServerZombies) because Wayland
	// servers never send wl_display.delete_id for server-allocated IDs.
	serverObjs        map[uint32]*objEntry
	serverZombies     []serverZombieRef
	serverZombieHead  int
	serverZombieCount int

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
		fd, ok, err := wlx.TakeWaylandSocket()
		if err != nil {
			return nil, fmt.Errorf("wlx/wire: %w", err)
		}
		if ok {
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
// Ownership of fd transfers to the returned Conn (including on error).
// FD_CLOEXEC and O_NONBLOCK are enabled on fd before use.
func ConnectFD(fd int) (*Conn, error) {
	return connectFD(fd, true)
}

func connectFD(fd int, closeOnErr bool) (*Conn, error) {
	if fd < 0 {
		return nil, fmt.Errorf("wlx/wire: invalid fd %d", fd)
	}
	closeErr := func(err error) (*Conn, error) {
		if closeOnErr {
			_ = unix.Close(fd)
		}
		return nil, err
	}
	closeFD, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		return closeErr(fmt.Errorf("wlx/wire: eventfd: %w", err))
	}
	rtWakeFD, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		_ = unix.Close(closeFD)
		return closeErr(fmt.Errorf("wlx/wire: eventfd: %w", err))
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		_ = unix.Close(rtWakeFD)
		_ = unix.Close(closeFD)
		return closeErr(fmt.Errorf("wlx/wire: set cloexec: %w", err))
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(rtWakeFD)
		_ = unix.Close(closeFD)
		return closeErr(fmt.Errorf("wlx/wire: set nonblock: %w", err))
	}

	c := &Conn{
		fd:         fd,
		closeFD:    closeFD,
		rtWakeFD:   rtWakeFD,
		nextGen:    1,
		clientObjs: make([]objEntry, 2, 64),
		serverObjs: make(map[uint32]*objEntry),
		outBytes:   make([]byte, 0, 4096),
		inBytes:    make([]byte, 0, 4096),
		recvOOB:    make([]byte, unix.CmsgSpace(recvFDBufCap*4)),
	}
	c.dispatchCond = sync.NewCond(&c.mu)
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
	if c.closed {
		return -1
	}
	return c.fd
}

func (c *Conn) MaxVersion(iface *wlx.InterfaceDesc) uint32 {
	if iface == nil {
		return 0
	}
	return iface.Version
}

func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fatalErr
}

func (c *Conn) wakeRoundtrips() {
	c.mu.Lock()
	wfd := c.rtWakeFD
	if wfd < 0 || c.closed {
		c.mu.Unlock()
		return
	}
	c.ioRefs++
	c.mu.Unlock()

	var one [8]byte
	one[0] = 1
	_, _ = unix.Write(wfd, one[:])

	c.releasePollFDs()
}

func (c *Conn) acquirePollFDs() (fd, closeFD, rtWakeFD int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.stateErrLocked(); err != nil {
		return -1, -1, -1, err
	}
	c.ioRefs++
	return c.fd, c.closeFD, c.rtWakeFD, nil
}

func (c *Conn) releasePollFDs() {
	c.mu.Lock()
	c.ioRefs--
	closeSock, closeEvt, closeRT := -1, -1, -1
	if c.closed && c.ioRefs == 0 {
		closeSock, c.fd = c.fd, -1
		closeEvt, c.closeFD = c.closeFD, -1
		closeRT, c.rtWakeFD = c.rtWakeFD, -1
	}
	c.mu.Unlock()
	if closeRT >= 0 {
		_ = unix.Close(closeRT)
	}
	if closeEvt >= 0 {
		_ = unix.Close(closeEvt)
	}
	if closeSock >= 0 {
		_ = unix.Close(closeSock)
	}
}

func (c *Conn) leaveRoundtripPoll() {
	if c.rtPollers.Add(-1) == 0 {
		c.mu.Lock()
		if !c.closed && c.rtPollers.Load() == 0 && c.rtWakeFD >= 0 {
			var buf [8]byte
			_, _ = unix.Read(c.rtWakeFD, buf[:])
		}
		c.mu.Unlock()
	}
}

func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	for _, q := range c.outFDs {
		_ = unix.Close(q.fd)
	}
	c.outFDs = nil
	for _, f := range c.inFDs {
		_ = unix.Close(f)
	}
	c.inFDs = nil
	if c.dispatchCond != nil {
		c.dispatchCond.Broadcast()
	}

	closeSock, closeEvt, closeRT := -1, -1, -1
	wakeToSignal := -1
	if c.ioRefs == 0 {
		closeSock, c.fd = c.fd, -1
		closeEvt, c.closeFD = c.closeFD, -1
		closeRT, c.rtWakeFD = c.rtWakeFD, -1
	} else {
		// Hold a temporary ref while signaling closeFD (which is never drained,
		// so every blocked poll() waiter observes POLLIN reliably).
		c.ioRefs++
		wakeToSignal = c.closeFD
	}
	c.mu.Unlock()

	if wakeToSignal >= 0 {
		var one [8]byte
		one[0] = 1
		_, _ = unix.Write(wakeToSignal, one[:])
		c.releasePollFDs()
	}
	if closeRT >= 0 {
		_ = unix.Close(closeRT)
	}
	if closeEvt >= 0 {
		_ = unix.Close(closeEvt)
	}
	if closeSock >= 0 {
		return unix.Close(closeSock)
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

// setFatalErrLocked records the first fatal error, closes all queued inbound
// and outbound FDs so none leak before Close, and wakes dispatch waiters.
func (c *Conn) setFatalErrLocked(err error) error {
	if c.fatalErr == nil {
		c.fatalErr = err
	}
	for _, f := range c.inFDs {
		_ = unix.Close(f)
	}
	c.inFDs = nil
	for _, q := range c.outFDs {
		_ = unix.Close(q.fd)
	}
	c.outFDs = nil
	if c.dispatchCond != nil {
		c.dispatchCond.Broadcast()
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

func (c *Conn) installServerObjLocked(id uint32, iface *wlx.InterfaceDesc, ver uint32, zombie bool) (uint64, error) {
	if id < minServerID {
		return 0, fmt.Errorf("wlx/wire: protocol error: invalid server new_id %#x (must be >= %#x)", id, minServerID)
	}
	if existing := c.serverObjs[id]; existing != nil {
		if existing.alive {
			return 0, fmt.Errorf("wlx/wire: protocol error: duplicate live server object id %#x", id)
		}
		if existing.zombie && c.serverZombieCount > 0 {
			c.serverZombieCount--
		}
	}
	gen := c.nextGenLocked()
	c.serverObjs[id] = &objEntry{
		iface:   iface,
		version: ver,
		gen:     gen,
		alive:   !zombie,
		zombie:  zombie,
	}
	if zombie {
		c.recordServerZombieLocked(id, gen)
	}
	return gen, nil
}

// recordServerZombieLocked appends a retired server-ID tombstone and evicts
// the oldest retired tombstones once serverZombieCount exceeds maxServerZombies.
// Live entries and reused IDs (newer gen) are never evicted.
func (c *Conn) recordServerZombieLocked(id uint32, gen uint64) {
	c.serverZombies = append(c.serverZombies, serverZombieRef{id: id, gen: gen})
	c.serverZombieCount++
	for c.serverZombieCount > maxServerZombies && c.serverZombieHead < len(c.serverZombies) {
		ref := c.serverZombies[c.serverZombieHead]
		c.serverZombieHead++
		if e := c.serverObjs[ref.id]; e != nil && e.zombie && e.gen == ref.gen {
			delete(c.serverObjs, ref.id)
			c.serverZombieCount--
		}
	}
	if c.serverZombieHead >= maxServerZombies && c.serverZombieHead*2 >= len(c.serverZombies) {
		n := copy(c.serverZombies, c.serverZombies[c.serverZombieHead:])
		c.serverZombies = c.serverZombies[:n]
		c.serverZombieHead = 0
	}
}

func (c *Conn) markZombieLocked(id uint32) {
	if id == displayObjectID || id == 0 {
		return
	}
	if e := c.lookupLocked(id); e != nil {
		wasZombie := e.zombie
		e.alive = false
		e.zombie = true
		e.handler = nil
		if id >= minServerID && !wasZombie {
			c.recordServerZombieLocked(id, e.gen)
		}
	}
}

func (c *Conn) deleteIDLocked(id uint32) {
	if id >= minServerID {
		if e := c.serverObjs[id]; e != nil && e.zombie && c.serverZombieCount > 0 {
			c.serverZombieCount--
		}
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
	if since := wlx.SigSince(msg.Signature); since > 1 && e.version < since {
		return wlx.Object{}, fmt.Errorf("%w: %s.%s requires v%d (bound v%d)", wlx.ErrUnsupported, iface.Name, msg.Name, since, e.version)
	}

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
// If the socket write buffer is temporarily full (EAGAIN) and an external caller
// holds an active PrepareRead, Flush returns unix.EAGAIN immediately so an
// event loop can register POLLOUT without blocking other event sources.
// Otherwise, Flush polls both POLLOUT and POLLIN (draining incoming socket
// bytes into the inbound buffer without dispatching callbacks) to avoid
// bidirectional Wayland socket deadlocks.
func (c *Conn) Flush() error {
	return c.flush(false, true)
}

// TryFlush attempts a non-blocking flush of queued outbound bytes and FDs,
// returning unix.EAGAIN immediately if the socket write buffer is full.
func (c *Conn) TryFlush() error {
	return c.flush(true, true)
}

func (c *Conn) flush(alwaysNonBlock, nonBlockWhenPrepared bool) error {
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
				if alwaysNonBlock || (nonBlockWhenPrepared && c.readPrepared > 0) {
					return unix.EAGAIN
				}
				fd, closeFD := c.fd, c.closeFD
				c.ioRefs++
				pfd := [2]unix.PollFd{
					{Fd: int32(fd), Events: unix.POLLOUT | unix.POLLIN},
					{Fd: int32(closeFD), Events: unix.POLLIN},
				}
				c.mu.Unlock()
				_, perr := unix.Poll(pfd[:], -1)
				c.releasePollFDs()
				c.mu.Lock()
				if err := c.stateErrLocked(); err != nil {
					return err
				}
				if perr == nil && pfd[0].Revents&unix.POLLIN != 0 {
					_ = c.readEventsLocked()
					if err := c.stateErrLocked(); err != nil {
						return err
					}
				}
				if perr != nil && !errors.Is(perr, unix.EINTR) {
					return c.setFatalErrLocked(fmt.Errorf("wlx/wire: pollout: %w", perr))
				}
				if pfd[0].Revents&unix.POLLNVAL != 0 {
					return c.setFatalErrLocked(wlx.ErrDisconnected)
				}
				continue
			}
			// On EPIPE/ECONNRESET, drain any queued wl_display.error before surfacing
			// the write error (matching libwayland's wl_display_flush behavior).
			if errors.Is(err, unix.EPIPE) || errors.Is(err, unix.ECONNRESET) {
				_ = c.readEventsLocked()
				if len(c.inBytes) > c.inOff {
					return fmt.Errorf("wlx/wire: sendmsg: %w", err)
				}
			}
			return c.setFatalErrLocked(fmt.Errorf("wlx/wire: sendmsg: %w", err))
		}
		if n == 0 {
			return c.setFatalErrLocked(wlx.ErrDisconnected)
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
	objID := binary.LittleEndian.Uint32(c.inBytes[c.inOff : c.inOff+4])
	word1 := binary.LittleEndian.Uint32(c.inBytes[c.inOff+4 : c.inOff+8])
	size := int(word1 >> 16)
	opcode := uint16(word1 & 0xFFFF)
	// Treat malformed headers as ready so DispatchPending immediately surfaces
	// the framing error instead of letting callers block in poll().
	if size < headerSize || size%4 != 0 {
		return true
	}
	if avail < size {
		return false
	}
	if objID == displayObjectID {
		return true
	}
	entry := c.lookupLocked(objID)
	if entry == nil || entry.iface == nil || int(opcode) >= len(entry.iface.Events) {
		return true
	}
	msg := &entry.iface.Events[opcode]
	needFDs := countMsgFDs(entry.version, msg)
	if len(c.inFDs) < needFDs {
		// Wait for ancillary FDs while the peer socket is open; surface
		// truncated-FD errors immediately once peerEOF is observed.
		return c.peerEOF != nil
	}
	return true
}

func (c *Conn) PrepareRead() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.stateErrLocked(); err != nil {
		return false, err
	}
	if c.hasCompleteMessageLocked() {
		return false, nil
	}
	if c.peerEOF != nil {
		return false, c.setFatalErrLocked(c.peerEOF)
	}
	c.readPrepared++
	return true, nil
}

func (c *Conn) CancelRead() {
	c.mu.Lock()
	if c.readPrepared > 0 {
		c.readPrepared--
	}
	c.mu.Unlock()
}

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
	if c.readPrepared > 0 {
		c.readPrepared--
	}
	return c.readEventsLocked()
}

func (c *Conn) readEventsLocked() error {
	bytesRead := 0
	for iter := 0; iter < maxReadPassIters && bytesRead < maxReadPassBytes; iter++ {
		if err := c.stateErrLocked(); err != nil {
			return err
		}
		if c.peerEOF != nil {
			if len(c.inBytes) > c.inOff {
				return nil
			}
			return c.setFatalErrLocked(c.peerEOF)
		}

		c.compactInLocked()
		if len(c.inBytes)-c.inOff >= maxInBytes {
			return c.setFatalErrLocked(fmt.Errorf("wlx/wire: inbound byte queue limit exceeded (%d bytes)", maxInBytes))
		}
		if len(c.inFDs) >= maxInFDs {
			return c.setFatalErrLocked(fmt.Errorf("wlx/wire: inbound fd queue limit exceeded (%d fds)", maxInFDs))
		}

		n, oobn, flags, err := c.recvmsgLocked()
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				return nil
			}
			if errors.Is(err, unix.ECONNRESET) && len(c.inBytes) > c.inOff {
				c.peerEOF = fmt.Errorf("wlx/wire: recvmsg: %w", err)
				return nil
			}
			return c.setFatalErrLocked(fmt.Errorf("wlx/wire: recvmsg: %w", err))
		}
		var gotFDs []int
		if oobn > 0 {
			scms, perr := unix.ParseSocketControlMessage(c.recvOOB[:oobn])
			if perr != nil {
				return c.setFatalErrLocked(fmt.Errorf("wlx/wire: parse cmsg: %w", perr))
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
			return c.setFatalErrLocked(fmt.Errorf("wlx/wire: ancillary control message truncated (MSG_CTRUNC)"))
		}

		if n == 0 && len(gotFDs) == 0 {
			// Preserve any complete events already buffered (especially wl_display.error
			// sent right before the compositor closed the socket) for DispatchPending.
			c.peerEOF = wlx.ErrDisconnected
			if len(c.inBytes) > c.inOff {
				return nil
			}
			return c.setFatalErrLocked(c.peerEOF)
		}

		if (len(c.inBytes)-c.inOff)+n > maxInBytes {
			for _, f := range gotFDs {
				_ = unix.Close(f)
			}
			return c.setFatalErrLocked(fmt.Errorf("wlx/wire: inbound byte queue limit exceeded (%d bytes)", maxInBytes))
		}
		if len(c.inFDs)+len(gotFDs) > maxInFDs {
			for _, f := range gotFDs {
				_ = unix.Close(f)
			}
			return c.setFatalErrLocked(fmt.Errorf("wlx/wire: inbound fd queue limit exceeded (%d fds)", maxInFDs))
		}

		c.inBytes = append(c.inBytes, c.recvBuf[:n]...)
		c.inFDs = append(c.inFDs, gotFDs...)
		bytesRead += n
	}
	return nil
}

func zeroArgDestructorOpcode(iface *wlx.InterfaceDesc, ver uint32) (uint16, bool) {
	if iface == nil {
		return 0, false
	}
	for op := range iface.Requests {
		req := &iface.Requests[op]
		if !req.IsDestructor || wlx.SkipSigSince(req.Signature) != "" {
			continue
		}
		if since := wlx.SigSince(req.Signature); since > 1 && ver < since {
			continue
		}
		return uint16(op), true
	}
	return 0, false
}

// disposeUnhandledEventLocked closes carried FDs and retires (destroying on the
// wire when a 0-arg destructor exists and the peer is still connected) any
// server-created new_id objects for an event whose target object has no handler.
func (c *Conn) disposeUnhandledEventLocked(msg *wlx.MsgDesc, args []wlx.Arg) {
	sig := wlx.SkipSigSince(msg.Signature)
	for i := 0; i < len(args); i++ {
		typ, _, rest, ok := wlx.NextSigArg(sig)
		if !ok {
			return
		}
		sig = rest
		switch typ {
		case 'h':
			wlx.CloseFD(args[i].FD())
		case 'n':
			child := args[i].Obj
			if child.IsZero() || c.liveEntryLocked(child) == nil {
				continue
			}
			if c.peerEOF == nil && child.Interface() != nil {
				if op, ok := zeroArgDestructorOpcode(child.Interface(), child.Version()); ok {
					_ = c.encodeRequestLocked(child.ID(), op, &child.Interface().Requests[op], 0, nil)
				}
			}
			c.markZombieLocked(child.ID())
		}
	}
}

type pendingEvent struct {
	handler wlx.EventHandler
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
			if c.peerEOF != nil {
				return pendingEvent{}, false, c.setFatalErrLocked(c.peerEOF)
			}
			return pendingEvent{}, false, nil
		}

		objID := binary.LittleEndian.Uint32(c.inBytes[c.inOff : c.inOff+4])
		word1 := binary.LittleEndian.Uint32(c.inBytes[c.inOff+4 : c.inOff+8])
		size := int(word1 >> 16)
		opcode := uint16(word1 & 0xFFFF)

		if size < headerSize || size%4 != 0 {
			return pendingEvent{}, false, c.setFatalErrLocked(fmt.Errorf("wlx/wire: invalid message size %d for object %d opcode %d", size, objID, opcode))
		}
		if avail < size {
			if c.peerEOF != nil {
				return pendingEvent{}, false, c.setFatalErrLocked(c.peerEOF)
			}
			return pendingEvent{}, false, nil
		}

		// Handle wl_display core events (ID 1) directly inside transport.
		if objID == displayObjectID {
			payload := c.inBytes[c.inOff+headerSize : c.inOff+size]
			c.inOff += size
			if err := c.handleDisplayEventLocked(opcode, payload); err != nil {
				return pendingEvent{}, false, c.setFatalErrLocked(err)
			}
			continue
		}

		entry := c.lookupLocked(objID)
		if entry == nil || entry.iface == nil || int(opcode) >= len(entry.iface.Events) {
			return pendingEvent{}, false, c.setFatalErrLocked(fmt.Errorf("wlx/wire: unexpected event opcode %d for object %d", opcode, objID))
		}
		msg := &entry.iface.Events[opcode]
		if since := wlx.SigSince(msg.Signature); since > 1 && entry.version < since {
			return pendingEvent{}, false, c.setFatalErrLocked(fmt.Errorf("wlx/wire: protocol error: %s.%s requires v%d (bound v%d)", entry.iface.Name, msg.Name, since, entry.version))
		}

		needFDs := countMsgFDs(entry.version, msg)
		if len(c.inFDs) < needFDs {
			if c.peerEOF != nil {
				return pendingEvent{}, false, c.setFatalErrLocked(fmt.Errorf("wlx/wire: %s truncated (need %d fd(s), have %d): %w", msg.Name, needFDs, len(c.inFDs), c.peerEOF))
			}
			return pendingEvent{}, false, nil
		}

		payload := c.inBytes[c.inOff+headerSize : c.inOff+size]
		c.inOff += size

		// Zombie object: drop payload, drain/close carried FDs, and register any
		// server-created child new_id as a zombie so subsequent events on that
		// orphaned child are also safely drained.
		if entry.zombie {
			if err := c.drainZombieEventLocked(entry.version, msg, payload); err != nil {
				return pendingEvent{}, false, c.setFatalErrLocked(err)
			}
			continue
		}

		nArgs, err := c.decodeEventArgsLocked(entry.version, msg, payload, argsDst)
		if err != nil {
			return pendingEvent{}, false, c.setFatalErrLocked(err)
		}

		handler := entry.handler
		// Server-side destructor events (e.g. wl_callback.done,
		// wp_presentation_feedback.presented/discarded) destroy the object.
		if msg.IsDestructor {
			c.markZombieLocked(objID)
		}
		if handler == nil {
			c.disposeUnhandledEventLocked(msg, argsDst[:nArgs])
			clear(argsDst[:nArgs])
			continue
		}
		return pendingEvent{
			handler: handler,
			opcode:  opcode,
			nArgs:   nArgs,
		}, true, nil
	}
}

func currentGoroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	const prefix = "goroutine "
	if n <= len(prefix) {
		return 0
	}
	var id uint64
	for i := len(prefix); i < n; i++ {
		ch := buf[i]
		if ch < '0' || ch > '9' {
			break
		}
		id = id*10 + uint64(ch-'0')
	}
	return id
}

// acquireDispatch serializes event dispatch across concurrent goroutines (such
// as concurrent Roundtrip callers) while allowing same-goroutine reentrant
// DispatchPending / Roundtrip calls from inside an active event callback.
func (c *Conn) acquireDispatch() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.dispatchDepth == 0 {
		if err := c.stateErrLocked(); err != nil {
			return false, err
		}
		if !c.hasCompleteMessageLocked() && c.peerEOF == nil {
			return false, nil
		}
	}

	c.mu.Unlock()
	goid := currentGoroutineID()
	c.mu.Lock()

	for {
		if err := c.stateErrLocked(); err != nil {
			return false, err
		}
		if c.dispatchDepth == 0 {
			if !c.hasCompleteMessageLocked() && c.peerEOF == nil {
				return false, nil
			}
			c.dispatchOwner = goid
			c.dispatchDepth = 1
			return true, nil
		}
		if goid != 0 && c.dispatchOwner == goid {
			c.dispatchDepth++
			return true, nil
		}
		c.dispatchCond.Wait()
	}
}

func (c *Conn) releaseDispatch() {
	c.mu.Lock()
	c.dispatchDepth--
	if c.dispatchDepth == 0 {
		c.dispatchOwner = 0
		c.dispatchCond.Broadcast()
	}
	c.mu.Unlock()
}

// DispatchPending dispatches all complete queued events without blocking on I/O.
func (c *Conn) DispatchPending() error {
	acquired, err := c.acquireDispatch()
	if err != nil || !acquired {
		return err
	}
	defer c.releaseDispatch()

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
		ev.handler(ev.opcode, argsBuf[:ev.nArgs])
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
	done   atomic.Bool
	fnDone atomic.Bool
	conn   *Conn
	pfd    [3]unix.PollFd
	fn     wlx.EventHandler
}

var roundtripPool = sync.Pool{
	New: func() any {
		w := &roundtripWaiter{}
		w.fn = func(opcode uint16, _ []wlx.Arg) {
			if opcode == 0 {
				conn := w.conn
				w.done.Store(true)
				if conn != nil && conn.rtPollers.Load() > 0 {
					conn.wakeRoundtrips()
				}
				w.fnDone.Store(true)
			}
		}
		return w
	},
}

// marshalSync atomically allocates a wl_callback, installs fn, and queues
// wl_display.sync under c.mu so a concurrent dispatcher can never observe
// wl_callback.done before fn is attached.
func (c *Conn) marshalSync(fn wlx.EventHandler) (wlx.Object, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.stateErrLocked(); err != nil {
		return wlx.Object{}, err
	}
	newID, newGen, err := c.allocClientIDLocked(&wlx.CoreCallbackDesc, 1)
	if err != nil {
		return wlx.Object{}, err
	}
	c.clientObjs[newID].handler = fn

	args := wlx.AcquireArgs()
	args[0] = wlx.NewIDArg()
	err = c.encodeRequestLocked(displayObjectID, 0, &wlx.CoreDisplayDesc.Requests[0], newID, args[:1])
	wlx.ReleaseArgs(args, 1)
	if err != nil {
		c.deleteIDLocked(newID)
		return wlx.Object{}, err
	}
	return wlx.NewObject(c, &wlx.CoreCallbackDesc, newID, 1, 0, newGen), nil
}

// Roundtrip sends wl_display.sync and dispatches until the server replies.
func (c *Conn) Roundtrip() error {
	w := roundtripPool.Get().(*roundtripWaiter)
	w.done.Store(false)
	w.fnDone.Store(false)
	w.conn = c

	cb, err := c.marshalSync(w.fn)
	if err != nil {
		w.conn = nil
		roundtripPool.Put(w)
		return err
	}

	err = c.waitRoundtrip(w)
	if !w.done.Load() {
		// Detach pooled handler on early error and let GC collect w instead of
		// pooling it in case another goroutine is mid-callback on w.fn.
		c.SetHandler(cb, nil)
		return err
	}
	if w.fnDone.Load() {
		// Safe to recycle w only once w.fn has completed its final access.
		w.conn = nil
		roundtripPool.Put(w)
	}
	return err
}

func (c *Conn) waitRoundtrip(w *roundtripWaiter) error {
	if err := c.flush(false, false); err != nil {
		// If Flush hit EPIPE/ECONNRESET after the compositor queued wl_display.error,
		// surface the decoded ProtocolError instead of a generic write error.
		if derr := c.DispatchPending(); derr != nil {
			var pe *wlx.ProtocolError
			if errors.As(derr, &pe) {
				return derr
			}
		}
		return err
	}

	for !w.done.Load() {
		if err := c.DispatchPending(); err != nil {
			return err
		}
		if w.done.Load() {
			return nil
		}
		ready, err := c.PrepareRead()
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		fd, closeFD, rtWakeFD, err := c.acquirePollFDs()
		if err != nil {
			c.CancelRead()
			return err
		}
		w.pfd[0] = unix.PollFd{Fd: int32(fd), Events: unix.POLLIN}
		w.pfd[1] = unix.PollFd{Fd: int32(closeFD), Events: unix.POLLIN}
		w.pfd[2] = unix.PollFd{Fd: int32(rtWakeFD), Events: unix.POLLIN}
		c.rtPollers.Add(1)
		if w.done.Load() {
			c.leaveRoundtripPoll()
			c.releasePollFDs()
			c.CancelRead()
			return nil
		}
		var perr error
		for {
			_, perr = unix.Poll(w.pfd[:], -1)
			if perr == nil || !errors.Is(perr, unix.EINTR) {
				break
			}
		}
		c.leaveRoundtripPoll()
		c.releasePollFDs()
		if perr != nil {
			c.CancelRead()
			return fmt.Errorf("wlx/wire: roundtrip poll: %w", perr)
		}
		if w.done.Load() {
			c.CancelRead()
			return nil
		}
		if w.pfd[1].Revents&unix.POLLIN != 0 || w.pfd[0].Revents&unix.POLLNVAL != 0 {
			c.CancelRead()
			return wlx.ErrDisconnected
		}
		if w.pfd[0].Revents != 0 {
			if err := c.ReadEvents(); err != nil {
				return err
			}
		} else {
			c.CancelRead()
		}
	}
	return nil
}
