package wlx

import (
	"fmt"
	"os"
	"strings"
)

// Backend selects which Wayland transport backend Connect should use.
type Backend uint8

const (
	// BackendAuto selects the best available backend (currently wire by default,
	// or overridden via WLX_BACKEND=wire|sys).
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

var openers = map[Backend]Opener{}

// RegisterBackend registers a Transport opener for wire or sys.
func RegisterBackend(b Backend, fn Opener) {
	openers[b] = fn
}

// Connect opens a Wayland connection using the requested backend.
// If opts.Backend is BackendAuto, the WLX_BACKEND environment variable ("wire"
// or "sys") takes precedence; otherwise wire is tried first, then sys.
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

	if b != BackendAuto {
		fn := openers[b]
		if fn == nil {
			return nil, fmt.Errorf("%w: backend %d not registered", ErrUnsupported, b)
		}
		return fn(opts)
	}

	if fn := openers[BackendWire]; fn != nil {
		if t, err := fn(opts); err == nil {
			return t, nil
		}
	}
	if fn := openers[BackendSys]; fn != nil {
		return fn(opts)
	}
	return nil, fmt.Errorf("%w: no wlx backend registered (import wlx/wire and/or wlx/sys)", ErrUnsupported)
}
