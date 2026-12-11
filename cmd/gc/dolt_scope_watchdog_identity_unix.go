//go:build unix

package main

import (
	"fmt"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// managedDoltScopeWatchdogProcessIdentity renders the watchdog's own process
// placement — pid, ppid, process group, session and whether it has a
// controlling terminal — for its log. When a watchdog is signaled, this is
// what tells an operator whose session it was in and who its parent was
// (ga-fjr5f). The signal's sender is not observable from signal.Notify.
func managedDoltScopeWatchdogProcessIdentity() string {
	sid, err := unix.Getsid(0)
	sidText := strconv.Itoa(sid)
	if err != nil {
		sidText = "unknown"
	}
	return fmt.Sprintf("pid=%d ppid=%d pgid=%d sid=%s tty=%s",
		os.Getpid(), os.Getppid(), syscall.Getpgrp(), sidText, managedDoltControllingTTY())
}

// managedDoltControllingTTY reports whether this process has a controlling
// terminal: opening /dev/tty succeeds only when it does. A detached watchdog
// must report "none".
func managedDoltControllingTTY() string {
	f, err := os.Open("/dev/tty")
	if err != nil {
		return "none"
	}
	_ = f.Close()
	return "present"
}
