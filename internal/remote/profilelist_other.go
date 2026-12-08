//go:build !linux

package remote

import "syscall"

// dieWithParent does nothing where there is no parent-death signal: the
// tool is still killed when its time is up or the command is cancelled.
func dieWithParent(*syscall.SysProcAttr) {}
