//go:build linux

package wire

import (
	"encoding/binary"
	"fmt"
	"strings"

	"ekesti.dev/wlx"
	"golang.org/x/sys/unix"
)

const (
	headerSize = 8
	// Matches libwayland's WL_BUFFER_DEFAULT_MAX_SIZE (src/connection.c):
	// libwayland-server rejects single messages larger than 4096 bytes.
	maxMsgSize = 4096
)

var zeroPad [3]byte

func pad4(n int) int {
	return (n + 3) &^ 3
}

// countMsgFDs returns how many incoming FD ('h') arguments msg requires when
// delivered to an object bound at objVersion, respecting the leading since
// version prefix in msg.Signature.
func countMsgFDs(objVersion uint32, msg *wlx.MsgDesc) int {
	if msg == nil {
		return 0
	}
	if since := wlx.SigSince(msg.Signature); since > 1 && objVersion < since {
		return 0
	}
	sig := wlx.SkipSigSince(msg.Signature)
	n := 0
	for i := 0; i < len(sig); i++ {
		if sig[i] == 'h' {
			n++
		}
	}
	return n
}

// encodeRequestLocked appends a wire-encoded Wayland request to c.outBytes and
// any dup'd file descriptors to c.outFDs. Caller must hold c.mu.
func (c *Conn) encodeRequestLocked(objID uint32, opcode uint16, msg *wlx.MsgDesc, newID uint32, args []wlx.Arg) error {
	startOff := len(c.outBytes)
	startFDs := len(c.outFDs)
	msgStartPos := c.outSentPos + uint64(startOff)

	rollback := func(err error) error {
		c.outBytes = c.outBytes[:startOff]
		for _, q := range c.outFDs[startFDs:] {
			_ = unix.Close(q.fd)
		}
		c.outFDs = c.outFDs[:startFDs]
		return err
	}

	// Reserve 8-byte header: [object_id: u32][size<<16 | opcode: u32].
	c.outBytes = append(c.outBytes, 0, 0, 0, 0, 0, 0, 0, 0)

	sig := wlx.SkipSigSince(msg.Signature)
	i := 0
	for {
		typ, nullable, rest, ok := wlx.NextSigArg(sig)
		if !ok {
			break
		}
		sig = rest
		if i >= len(args) {
			return rollback(fmt.Errorf("wlx/wire: %s missing arg %d", msg.Name, i))
		}
		a := args[i]
		switch typ {
		case 'i', 'u', 'f':
			c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, uint32(a.U64))

		case 'o':
			var id uint32
			if a.Obj.IsZero() {
				if !nullable {
					return rollback(fmt.Errorf("wlx/wire: %s arg %d: null object for non-nullable argument", msg.Name, i))
				}
			} else {
				if c.liveEntryLocked(a.Obj) == nil {
					return rollback(wlx.ErrDestroyed)
				}
				id = a.Obj.ID()
			}
			c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, id)

		case 'n':
			if newID == 0 {
				return rollback(fmt.Errorf("wlx/wire: %s requires non-nil newIface for new_id arg", msg.Name))
			}
			c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, newID)

		case 's':
			if !a.HasStr {
				if !nullable {
					return rollback(fmt.Errorf("wlx/wire: %s arg %d: null string for non-nullable argument", msg.Name, i))
				}
				c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, 0)
			} else {
				if strings.IndexByte(a.Str, 0) >= 0 {
					return rollback(fmt.Errorf("wlx/wire: %s arg %d: string contains embedded NUL byte", msg.Name, i))
				}
				n := len(a.Str) + 1 // Wayland string length includes NUL terminator.
				if n > maxMsgSize-headerSize {
					return rollback(fmt.Errorf("wlx/wire: %s arg %d: string too large (%d bytes)", msg.Name, i, n))
				}
				c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, uint32(n))
				c.outBytes = append(c.outBytes, a.Str...)
				c.outBytes = append(c.outBytes, 0)
				c.outBytes = append(c.outBytes, zeroPad[:pad4(n)-n]...)
			}

		case 'a':
			n := len(a.Bytes)
			if n > maxMsgSize-headerSize {
				return rollback(fmt.Errorf("wlx/wire: %s arg %d: array too large (%d bytes)", msg.Name, i, n))
			}
			c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, uint32(n))
			c.outBytes = append(c.outBytes, a.Bytes...)
			c.outBytes = append(c.outBytes, zeroPad[:pad4(n)-n]...)

		case 'h':
			fd := a.FD()
			if fd < 0 {
				return rollback(fmt.Errorf("wlx/wire: %s arg %d: invalid fd %d", msg.Name, i, fd))
			}
			dupFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				return rollback(fmt.Errorf("wlx/wire: dup fd %d: %w", fd, err))
			}
			c.outFDs = append(c.outFDs, queuedFD{fd: dupFD, msgStart: msgStartPos})

		default:
			return rollback(fmt.Errorf("wlx/wire: unknown signature char %q in %s", typ, msg.Name))
		}
		i++
	}
	if i != len(args) {
		return rollback(fmt.Errorf("wlx/wire: %s expects %d args, got %d", msg.Name, i, len(args)))
	}

	msgLen := len(c.outBytes) - startOff
	if msgLen > maxMsgSize || msgLen%4 != 0 {
		return rollback(fmt.Errorf("wlx/wire: %s encoded size %d invalid", msg.Name, msgLen))
	}
	binary.LittleEndian.PutUint32(c.outBytes[startOff:startOff+4], objID)
	binary.LittleEndian.PutUint32(c.outBytes[startOff+4:startOff+8], (uint32(msgLen)<<16)|uint32(opcode))
	return nil
}

// decodeEventArgsLocked decodes payload (after the 8-byte header) into dst.
// Caller must hold c.mu. On error, any FDs already popped from c.inFDs are closed.
func (c *Conn) decodeEventArgsLocked(parentVersion uint32, msg *wlx.MsgDesc, payload []byte, dst []wlx.Arg) (int, error) {
	off := 0
	sig := wlx.SkipSigSince(msg.Signature)
	i := 0

	fail := func(err error) (int, error) {
		wlx.CloseEventFDs(msg.Signature, dst[:i])
		return 0, err
	}

	for {
		typ, nullable, rest, ok := wlx.NextSigArg(sig)
		if !ok {
			break
		}
		sig = rest
		if i >= len(dst) {
			return fail(fmt.Errorf("wlx/wire: %s exceeds %d event args", msg.Name, len(dst)))
		}
		switch typ {
		case 'i', 'u', 'f':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated scalar arg %d", msg.Name, i))
			}
			dst[i] = wlx.Arg{U64: uint64(binary.LittleEndian.Uint32(payload[off : off+4]))}
			off += 4

		case 's':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated string len arg %d", msg.Name, i))
			}
			n := int(binary.LittleEndian.Uint32(payload[off : off+4]))
			off += 4
			if n == 0 {
				if !nullable {
					return fail(fmt.Errorf("wlx/wire: %s arg %d: null string for non-nullable argument", msg.Name, i))
				}
				dst[i] = wlx.Arg{}
			} else {
				padded := pad4(n)
				if n < 0 || padded < n || padded > len(payload)-off {
					return fail(fmt.Errorf("wlx/wire: %s truncated string body arg %d (len=%d)", msg.Name, i, n))
				}
				if payload[off+n-1] != 0 {
					return fail(fmt.Errorf("wlx/wire: %s string arg %d missing NUL terminator", msg.Name, i))
				}
				dst[i] = wlx.StringArg(string(payload[off : off+n-1]))
				off += padded
			}

		case 'a':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated array len arg %d", msg.Name, i))
			}
			n := int(binary.LittleEndian.Uint32(payload[off : off+4]))
			off += 4
			padded := pad4(n)
			if n < 0 || padded < n || padded > len(payload)-off {
				return fail(fmt.Errorf("wlx/wire: %s truncated array body arg %d (len=%d)", msg.Name, i, n))
			}
			var b []byte
			if n > 0 {
				b = make([]byte, n)
				copy(b, payload[off:off+n])
			}
			off += padded
			dst[i] = wlx.ArrayArg(b)

		case 'o':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated object arg %d", msg.Name, i))
			}
			refID := binary.LittleEndian.Uint32(payload[off : off+4])
			off += 4
			if refID == 0 {
				if !nullable {
					return fail(fmt.Errorf("wlx/wire: protocol error: %s arg %d: null object for non-nullable argument", msg.Name, i))
				}
				dst[i] = wlx.ObjectArg(wlx.Object{})
			} else {
				e := c.lookupLocked(refID)
				if e == nil {
					return fail(fmt.Errorf("wlx/wire: protocol error: %s arg %d: unknown object id %d", msg.Name, i, refID))
				}
				if i < len(msg.Types) && msg.Types[i] != nil {
					expected := msg.Types[i]
					if e.iface == nil || (e.iface != expected && e.iface.Name != expected.Name) {
						gotName := "<nil>"
						if e.iface != nil {
							gotName = e.iface.Name
						}
						return fail(fmt.Errorf("wlx/wire: protocol error: %s arg %d: object %d interface %q != expected %q", msg.Name, i, refID, gotName, expected.Name))
					}
				}
				if e.zombie {
					// Match libwayland's WL_ZOMBIE_OBJECT demarshaling: deliver a
					// zero (NULL) object when an in-flight event references a
					// locally destroyed object.
					dst[i] = wlx.ObjectArg(wlx.Object{})
				} else {
					dst[i] = wlx.ObjectArg(wlx.NewObject(c, e.iface, refID, e.version, 0, e.gen))
				}
			}

		case 'n':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated new_id arg %d", msg.Name, i))
			}
			newID := binary.LittleEndian.Uint32(payload[off : off+4])
			off += 4
			var targetIface *wlx.InterfaceDesc
			if i < len(msg.Types) {
				targetIface = msg.Types[i]
			}
			gen, err := c.installServerObjLocked(newID, targetIface, parentVersion, false)
			if err != nil {
				return fail(err)
			}
			dst[i] = wlx.Arg{
				U64: uint64(newID),
				Obj: wlx.NewObject(c, targetIface, newID, parentVersion, 0, gen),
			}

		case 'h':
			fd, ok := c.popInFDLocked()
			if !ok {
				return fail(fmt.Errorf("wlx/wire: %s missing fd for arg %d", msg.Name, i))
			}
			dst[i] = wlx.FDArg(fd)

		default:
			return fail(fmt.Errorf("wlx/wire: unknown event signature char %q in %s", typ, msg.Name))
		}
		i++
	}
	if off != len(payload) {
		return fail(fmt.Errorf("wlx/wire: %s payload length mismatch: consumed %d of %d bytes", msg.Name, off, len(payload)))
	}
	return i, nil
}

// drainZombieEventLocked drops an in-flight event targeting a zombie object:
// closes any carried FDs so the ancillary queue stays aligned, AND registers
// any server-created child new_id as a zombie so follow-up events on that
// orphaned child are also safely drained instead of breaking the connection.
func (c *Conn) drainZombieEventLocked(parentVersion uint32, msg *wlx.MsgDesc, payload []byte) error {
	off := 0
	sig := wlx.SkipSigSince(msg.Signature)
	i := 0
	for {
		typ, _, rest, ok := wlx.NextSigArg(sig)
		if !ok {
			if off != len(payload) {
				return fmt.Errorf("wlx/wire: zombie %s payload length mismatch: consumed %d of %d bytes", msg.Name, off, len(payload))
			}
			return nil
		}
		sig = rest
		switch typ {
		case 'i', 'u', 'f', 'o':
			if off+4 > len(payload) {
				return fmt.Errorf("wlx/wire: zombie %s truncated scalar/object arg %d", msg.Name, i)
			}
			off += 4
		case 's', 'a':
			if off+4 > len(payload) {
				return fmt.Errorf("wlx/wire: zombie %s truncated length arg %d", msg.Name, i)
			}
			n := int(binary.LittleEndian.Uint32(payload[off : off+4]))
			off += 4
			padded := pad4(n)
			if n < 0 || padded < n || padded > len(payload)-off {
				return fmt.Errorf("wlx/wire: zombie %s truncated body arg %d (len=%d)", msg.Name, i, n)
			}
			off += padded
		case 'n':
			if off+4 > len(payload) {
				return fmt.Errorf("wlx/wire: zombie %s truncated new_id arg %d", msg.Name, i)
			}
			newID := binary.LittleEndian.Uint32(payload[off : off+4])
			off += 4
			var targetIface *wlx.InterfaceDesc
			if i < len(msg.Types) {
				targetIface = msg.Types[i]
			}
			if _, err := c.installServerObjLocked(newID, targetIface, parentVersion, true); err != nil {
				return err
			}
		case 'h':
			if fd, ok := c.popInFDLocked(); ok {
				_ = unix.Close(fd)
			}
		}
		i++
	}
}
