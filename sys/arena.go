//go:build linux && (amd64 || arm64)

package sys

import (
	"fmt"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ekesti/wlx"
	"golang.org/x/sys/unix"
)

// C ABI definitions matching <wayland-util.h> on 64-bit Linux (amd64/arm64).
type cWLMessage struct {
	name      uintptr
	signature uintptr
	types     uintptr
}

type cWLInterface struct {
	name        uintptr
	version     int32
	methodCount int32
	methods     uintptr
	eventCount  int32
	_pad        int32
	events      uintptr
}

type cWLArray struct {
	size  uintptr
	alloc uintptr
	data  uintptr
}

// cArena allocates immutable C-stable memory via anonymous mmap so Go's GC
// never moves or scans wl_interface / wl_message / C-string structures handed
// to libwayland-client.
type cArena struct {
	chunks [][]byte
	cur    []byte
	off    int
}

const arenaChunkSize = 64 * 1024

func (a *cArena) alloc(n, align int) uintptr {
	if align > 1 {
		a.off = (a.off + align - 1) &^ (align - 1)
	}
	if a.cur == nil || a.off+n > len(a.cur) {
		sz := arenaChunkSize
		if n > sz {
			sz = (n + 4095) &^ 4095
		}
		mem, err := unix.Mmap(-1, 0, sz, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
		if err != nil {
			panic(fmt.Sprintf("wlx/sys: cArena mmap: %v", err))
		}
		a.chunks = append(a.chunks, mem)
		a.cur = mem
		a.off = 0
	}
	p := uintptr(unsafe.Pointer(&a.cur[a.off]))
	a.off += n
	return p
}

func (a *cArena) cstr(s string) uintptr {
	p := a.alloc(len(s)+1, 1)
	dst := unsafe.Slice((*byte)(cptr(p)), len(s)+1)
	copy(dst, s)
	dst[len(s)] = 0
	return p
}

func (a *cArena) ptrArray(ptrs []uintptr) uintptr {
	if len(ptrs) == 0 {
		return 0
	}
	p := a.alloc(len(ptrs)*8, 8)
	dst := unsafe.Slice((*uintptr)(cptr(p)), len(ptrs))
	copy(dst, ptrs)
	return p
}

var (
	ifaceMu    sync.Mutex
	ifaceArena cArena
	ifaceCache = make(map[*wlx.InterfaceDesc]uintptr)
)

// cInterfacePtr returns the C `const struct wl_interface*` for desc.
// Core interfaces (desc.IsCore) are resolved via dlsym from libwayland-client.so
// so WSI drivers and libwayland see canonical symbol addresses; extension
// interfaces are materialized automatically into cArena on first use.
func cInterfacePtr(desc *wlx.InterfaceDesc) (uintptr, error) {
	if desc == nil {
		return 0, nil
	}
	ifaceMu.Lock()
	defer ifaceMu.Unlock()
	return cInterfacePtrLocked(desc)
}

func cInterfacePtrLocked(desc *wlx.InterfaceDesc) (uintptr, error) {
	if desc == nil {
		return 0, nil
	}
	if p, ok := ifaceCache[desc]; ok {
		return p, nil
	}

	if desc.IsCore {
		addr, err := purego.Dlsym(libHandle, desc.Name+"_interface")
		if err == nil && addr != 0 {
			ifaceCache[desc] = addr
			return addr, nil
		}
		// Fallback to cArena if a newer core interface isn't in an older libwayland-client.
	}

	// Pre-allocate and cache the wl_interface struct BEFORE materializing message
	// type arrays so cyclic/self-referential interfaces terminate cleanly.
	p := ifaceArena.alloc(int(unsafe.Sizeof(cWLInterface{})), 8)
	ifaceCache[desc] = p

	methodsPtr, err := materializeMessagesLocked(desc.Requests)
	if err != nil {
		return 0, err
	}
	eventsPtr, err := materializeMessagesLocked(desc.Events)
	if err != nil {
		return 0, err
	}

	ci := (*cWLInterface)(cptr(p))
	ci.name = ifaceArena.cstr(desc.Name)
	ci.version = int32(desc.Version)
	ci.methodCount = int32(len(desc.Requests))
	ci.methods = methodsPtr
	ci.eventCount = int32(len(desc.Events))
	ci.events = eventsPtr
	return p, nil
}

func materializeMessagesLocked(msgs []wlx.MsgDesc) (uintptr, error) {
	if len(msgs) == 0 {
		return 0, nil
	}
	msgSize := int(unsafe.Sizeof(cWLMessage{}))
	base := ifaceArena.alloc(len(msgs)*msgSize, 8)
	out := unsafe.Slice((*cWLMessage)(cptr(base)), len(msgs))
	for i := range msgs {
		m := &msgs[i]
		var typesPtr uintptr
		if len(m.Types) > 0 {
			ptrs := make([]uintptr, len(m.Types))
			for j, td := range m.Types {
				tp, err := cInterfacePtrLocked(td)
				if err != nil {
					return 0, err
				}
				ptrs[j] = tp
			}
			typesPtr = ifaceArena.ptrArray(ptrs)
		}
		out[i] = cWLMessage{
			name:      ifaceArena.cstr(m.Name),
			signature: ifaceArena.cstr(m.Signature),
			types:     typesPtr,
		}
	}
	return base, nil
}

// cptr converts a C memory address (from mmap or libwayland-client) to unsafe.Pointer.
//
//go:nosplit
func cptr(addr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&addr))
}
