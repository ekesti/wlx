//go:build !unix

package wlx

// CloseArgFDs is a no-op on non-Unix platforms.
func CloseArgFDs(args []Arg) {}
