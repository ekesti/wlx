package wlx

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Backend selects which Wayland transport backend Connect should use.
type Backend uint8

const (
	// BackendAuto selects the best available backend (wire first, falling back
	// to sys; overridden via WLX_BACKEND=wire|sys).
	BackendAuto Backend = iota
	// BackendWire forces the pure-Go Wayland wire protocol backend.
	BackendWire
	// BackendSys forces the libwayland-client backend (via purego + c0).
	BackendSys
)

// Options configures Connect.
type Options struct {
	Backend Backend
	// Display overrides WAYLAND_DISPLAY when non-empty.
	Display string
}

// Opener opens a Transport for a given Backend.
// Backends register themselves via RegisterBackend when imported.
type Opener func(opts Options) (Transport, error)

// FDOpener opens a Transport from an already-connected socket file descriptor.
// Ownership of fd transfers to the returned Transport on success; on error,
// fd remains open and owned by the caller so Connect can try another backend
// on the same inherited socket or close fd before returning.
type FDOpener func(fd int) (Transport, error)

var (
	openersMu       sync.RWMutex
	openers         = map[Backend]Opener{}
	fdOpeners       = map[Backend]FDOpener{}
	waylandSocketMu sync.Mutex
)

// TakeWaylandSocket atomically consumes and unsets the WAYLAND_SOCKET
// environment variable per the Wayland client spec, returning the inherited
// file descriptor if set. Intended for Transport implementations.
func TakeWaylandSocket() (int, bool, error) {
	waylandSocketMu.Lock()
	defer waylandSocketMu.Unlock()

	raw := os.Getenv("WAYLAND_SOCKET")
	if raw == "" {
		return -1, false, nil
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 0 {
		return -1, true, fmt.Errorf("wlx: invalid WAYLAND_SOCKET %q", raw)
	}
	_ = os.Unsetenv("WAYLAND_SOCKET")
	return fd, true, nil
}

// RegisterBackend registers a Transport opener for wire or sys.
func RegisterBackend(b Backend, fn Opener) {
	openersMu.Lock()
	openers[b] = fn
	delete(fdOpeners, b)
	openersMu.Unlock()
}

// RegisterFDBackend registers an inherited-FD Transport opener for wire or sys
// so Connect preserves WAYLAND_SOCKET across automatic backend fallback.
func RegisterFDBackend(b Backend, fn FDOpener) {
	openersMu.Lock()
	fdOpeners[b] = fn
	openersMu.Unlock()
}

func getOpener(b Backend) Opener {
	openersMu.RLock()
	fn := openers[b]
	openersMu.RUnlock()
	return fn
}

func getFDOpener(b Backend) FDOpener {
	openersMu.RLock()
	fn := fdOpeners[b]
	openersMu.RUnlock()
	return fn
}

func connectInheritedFD(b Backend, fd int) (Transport, error) {
	if b != BackendAuto {
		fn := getFDOpener(b)
		if fn == nil {
			CloseFD(fd)
			if getOpener(b) != nil {
				return nil, fmt.Errorf("%w: backend %d does not support inherited WAYLAND_SOCKET", ErrUnsupported, b)
			}
			return nil, fmt.Errorf("%w: backend %d not registered", ErrUnsupported, b)
		}
		t, err := fn(fd)
		if err != nil {
			CloseFD(fd)
			return nil, err
		}
		return t, nil
	}

	var wireErr error
	if fn := getFDOpener(BackendWire); fn != nil {
		t, err := fn(fd)
		if err == nil {
			return t, nil
		}
		wireErr = err
	}
	if fn := getFDOpener(BackendSys); fn != nil {
		t, err := fn(fd)
		if err == nil {
			return t, nil
		}
		CloseFD(fd)
		if wireErr != nil {
			return nil, errors.Join(wireErr, err)
		}
		return nil, err
	}
	CloseFD(fd)
	if wireErr != nil {
		return nil, wireErr
	}
	return nil, fmt.Errorf("%w: no wlx backend registered (import wlx/wire and/or wlx/sys)", ErrUnsupported)
}

// Connect opens a Wayland connection using the requested backend.
// If opts.Backend is BackendAuto, WLX_BACKEND ("wire" or "sys") takes
// precedence; otherwise wire is tried first, then sys.
func Connect(opts Options) (Transport, error) {
	b := opts.Backend
	if b == BackendAuto {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("WLX_BACKEND"))) {
		case "wire":
			b = BackendWire
		case "sys":
			b = BackendSys
		}
	}

	if opts.Display == "" {
		// Claim WAYLAND_SOCKET once before backend selection so a backend
		// initialization failure can never consume the inherited FD and then
		// silently fall back to ambient WAYLAND_DISPLAY.
		if b == BackendAuto || getFDOpener(b) != nil {
			fd, hasSock, err := TakeWaylandSocket()
			if err != nil {
				return nil, err
			}
			if hasSock {
				return connectInheritedFD(b, fd)
			}
		}
	}

	if b != BackendAuto {
		fn := getOpener(b)
		if fn == nil {
			return nil, fmt.Errorf("%w: backend %d not registered", ErrUnsupported, b)
		}
		return fn(opts)
	}

	var wireErr error
	if fn := getOpener(BackendWire); fn != nil {
		t, err := fn(opts)
		if err == nil {
			return t, nil
		}
		wireErr = err
	}
	if fn := getOpener(BackendSys); fn != nil {
		t, err := fn(opts)
		if err == nil {
			return t, nil
		}
		if wireErr != nil {
			return nil, errors.Join(wireErr, err)
		}
		return nil, err
	}
	if wireErr != nil {
		return nil, wireErr
	}
	return nil, fmt.Errorf("%w: no wlx backend registered (import wlx/wire and/or wlx/sys)", ErrUnsupported)
}

// ClampVersion returns the safe bind version for iface given the compositor's
// advertised version, the caller's desired maximum, and conn.MaxVersion(iface).
func ClampVersion(conn Transport, iface *InterfaceDesc, advertised, maxWanted uint32) uint32 {
	v := min(advertised, maxWanted)
	if conn != nil {
		if capVer := conn.MaxVersion(iface); capVer > 0 {
			v = min(v, capVer)
		}
	}
	return v
}
