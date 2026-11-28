//go:build windows

package main

import "syscall"

func platformManagedDoltSQLServerSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

func platformCloseOnExec(fd int) {
}

// platformManagedDoltDetachedSysProcAttr starts a production managed-Dolt
// process in its own process group, as platformManagedDoltSQLServerSysProcAttr
// does: Windows has no session to leave.
func platformManagedDoltDetachedSysProcAttr() *syscall.SysProcAttr {
	return platformManagedDoltSQLServerSysProcAttr()
}
