//go:build unix

package amhelper

import "syscall"

// A misplaced FIFO must not block open before we can check the file type.
const coverOpenFlags = syscall.O_NONBLOCK
