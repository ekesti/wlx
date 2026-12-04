//go:build linux

package wire

import (
	"encoding/binary"
	"fmt"

	"github.com/ekesti/wlx"
	"golang.org/x/sys/unix"
)

const (
	headerSize = 8
	maxMsgSize = 0xFFFF
)

func pad4(n int) int {
	return (n + 3) &^ 3
}

// encodeRequestLocked appends a wire-encoded Wayland request to c.outBytes and
// any dup'd file descriptors to c.outFDs. Caller must hold c.mu.
func (c *Conn) encodeRequestLocked(objID uint32, opcode uint16, msg *wlx.MsgDesc, newID uint32, args []wlx.Arg) error {
	startOff := len(c.outBytes)
	startFDs := len(c.outFDs)

	rollback := func(err error) error {
		c.outBytes = c.outBytes[:startOff]
		for _, fd := range c.outFDs[startFDs:] {
			_ = unix.Close(fd)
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
			id := a.Obj.ID()
			if id == 0 && !nullable {
				return rollback(fmt.Errorf("wlx/wire: %s arg %d: null object for non-nullable argument", msg.Name, i))
			}
			c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, id)

		case 'n':
			c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, newID)

		case 's':
			if !a.HasStr {
				if !nullable {
					return rollback(fmt.Errorf("wlx/wire: %s arg %d: null string for non-nullable argument", msg.Name, i))
				}
				c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, 0)
			} else {
				n := len(a.Str) + 1 // Wayland string length includes NUL terminator.
				c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, uint32(n))
				c.outBytes = append(c.outBytes, a.Str...)
				c.outBytes = append(c.outBytes, 0)
				for p := pad4(n) - n; p > 0; p-- {
					c.outBytes = append(c.outBytes, 0)
				}
			}

		case 'a':
			n := len(a.Bytes)
			c.outBytes = binary.LittleEndian.AppendUint32(c.outBytes, uint32(n))
			c.outBytes = append(c.outBytes, a.Bytes...)
			for p := pad4(n) - n; p > 0; p-- {
				c.outBytes = append(c.outBytes, 0)
			}

		case 'h':
			fd := a.FD()
			if fd < 0 {
				return rollback(fmt.Errorf("wlx/wire: %s arg %d: invalid fd %d", msg.Name, i, fd))
			}
			dupFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				return rollback(fmt.Errorf("wlx/wire: dup fd %d: %w", fd, err))
			}
			c.outFDs = append(c.outFDs, dupFD)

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
		typ, _, rest, ok := wlx.NextSigArg(sig)
		if !ok {
			break
		}
		sig = rest
		if i >= len(dst) {
			return fail(fmt.Errorf("wlx/wire: %s exceeds %d event args", msg.Name, len(dst)))
		}
		switch typ {
		case 'i':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated int arg %d", msg.Name, i))
			}
			dst[i] = wlx.IntArg(int32(binary.LittleEndian.Uint32(payload[off : off+4])))
			off += 4

		case 'u':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated uint arg %d", msg.Name, i))
			}
			dst[i] = wlx.UintArg(binary.LittleEndian.Uint32(payload[off : off+4]))
			off += 4

		case 'f':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated fixed arg %d", msg.Name, i))
			}
			dst[i] = wlx.FixedArg(wlx.Fixed(int32(binary.LittleEndian.Uint32(payload[off : off+4]))))
			off += 4

		case 's':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated string len arg %d", msg.Name, i))
			}
			n := int(binary.LittleEndian.Uint32(payload[off : off+4]))
			off += 4
			if n == 0 {
				dst[i] = wlx.Arg{}
			} else {
				padded := pad4(n)
				if off+padded > len(payload) {
					return fail(fmt.Errorf("wlx/wire: %s truncated string body arg %d (len=%d)", msg.Name, i, n))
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
			if off+padded > len(payload) {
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
				dst[i] = wlx.ObjectArg(wlx.Object{})
			} else {
				var targetIface *wlx.InterfaceDesc
				var targetVer uint32
				if e := c.lookupLocked(refID); e != nil {
					targetIface = e.iface
					targetVer = e.version
				} else if i < len(msg.Types) {
					targetIface = msg.Types[i]
				}
				dst[i] = wlx.ObjectArg(wlx.NewObject(c, targetIface, refID, targetVer, 0))
			}

		case 'n':
			if off+4 > len(payload) {
				return fail(fmt.Errorf("wlx/wire: %s truncated new_id arg %d", msg.Name, i))
			}
			newID := binary.LittleEndian.Uint32(payload[off : off+4])
			off += 4
			if newID < minServerID {
				return fail(fmt.Errorf("wlx/wire: %s invalid server new_id %#x (must be >= %#x)", msg.Name, newID, minServerID))
			}
			var targetIface *wlx.InterfaceDesc
			if i < len(msg.Types) {
				targetIface = msg.Types[i]
			}
			c.serverObjs[newID] = &objEntry{
				iface:   targetIface,
				version: parentVersion,
				alive:   true,
			}
			dst[i] = wlx.Arg{
				U64: uint64(newID),
				Obj: wlx.NewObject(c, targetIface, newID, parentVersion, 0),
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
	return i, nil
}
