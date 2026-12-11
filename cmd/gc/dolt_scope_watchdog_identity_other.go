//go:build !unix

package main

import (
	"fmt"
	"os"
)

// managedDoltScopeWatchdogProcessIdentity renders the watchdog's pid and ppid
// for its log. Process groups, sessions and controlling terminals are Unix
// notions, so off Unix they read "n/a".
func managedDoltScopeWatchdogProcessIdentity() string {
	return fmt.Sprintf("pid=%d ppid=%d pgid=n/a sid=n/a tty=n/a", os.Getpid(), os.Getppid())
}
