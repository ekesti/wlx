//go:build !unix

package wlx

// CloseFD is a no-op on non-Unix platforms.
func CloseFD(fd int) {}
