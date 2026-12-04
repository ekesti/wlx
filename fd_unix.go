//go:build unix

package wlx

import "syscall"

// CloseFD closes fd if non-negative. Used by transports and generated listeners
// when an incoming event carrying FDs has no registered callback.
func CloseFD(fd int) {
	if fd >= 0 {
		_ = syscall.Close(fd)
	}
}
