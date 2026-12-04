//go:build unix

package wlx

import "syscall"

// CloseArgFDs closes any file descriptor arguments in args.
// Used by transports and generated listeners when an incoming event carrying FDs
// has no registered handler.
func CloseArgFDs(args []Arg) {
	for i := range args {
		if args[i].Kind == ArgFD {
			if fd := args[i].FD(); fd >= 0 {
				_ = syscall.Close(fd)
			}
		}
	}
}
