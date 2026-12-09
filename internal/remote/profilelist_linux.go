package remote

import "syscall"

// dieWithParent makes the kernel kill the child when the thread that
// started it dies: a claude-profile that hangs does not outlive a
// claude-teleport that was interrupted or killed while waiting for it.
func dieWithParent(a *syscall.SysProcAttr) { a.Pdeathsig = syscall.SIGKILL }
