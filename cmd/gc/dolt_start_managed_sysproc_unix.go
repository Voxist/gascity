//go:build !windows

package main

import "syscall"

func platformManagedDoltSQLServerSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

func platformCloseOnExec(fd int) {
	syscall.CloseOnExec(fd)
}

// platformManagedDoltDetachedSysProcAttr starts a production managed-Dolt
// process (the server, and its scope watchdog) in a new session (ga-fjr5f).
// Setsid, not just Setpgid: a new process group still belongs to the caller's
// session and controlling terminal, so a server or scope watchdog started from
// an agent session was signaled when that session was torn down, and the
// server died with it. A new session has no controlling terminal and outlives
// the caller's. Setsid also makes the child its own process-group leader, so
// group semantics are unchanged.
func platformManagedDoltDetachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
