//go:build unix

package main

import (
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// assertManagedDoltWatchdogLeadsOwnSession checks the scope watchdog's
// placement (ga-fjr5f): it leads a new session, not the caller's, and the
// server it started is inside that session, so tearing down the caller's
// session cannot signal either.
func assertManagedDoltWatchdogLeadsOwnSession(t *testing.T, watchdogPID, doltPID int) {
	t.Helper()
	callerSID, err := unix.Getsid(0)
	if err != nil {
		t.Fatalf("getsid(self): %v", err)
	}
	watchdogSID, err := unix.Getsid(watchdogPID)
	if err != nil {
		t.Fatalf("getsid(watchdog %d): %v", watchdogPID, err)
	}
	if watchdogSID == callerSID {
		t.Fatalf("watchdog pid %d is in the caller's session %d; tearing that session down "+
			"would signal it and kill the managed server (ga-fjr5f)", watchdogPID, callerSID)
	}
	if watchdogSID != watchdogPID {
		t.Fatalf("watchdog pid %d is in session %d, want it to lead its own session", watchdogPID, watchdogSID)
	}
	if doltSID, err := unix.Getsid(doltPID); err != nil || doltSID != watchdogSID {
		t.Fatalf("dolt pid %d session = %d (err %v), want the watchdog's session %d", doltPID, doltSID, err, watchdogSID)
	}
}

// signalManagedDoltWatchdogTerm sends the scope watchdog SIGTERM.
func signalManagedDoltWatchdogTerm(t *testing.T, watchdogPID int) {
	t.Helper()
	if err := syscall.Kill(watchdogPID, syscall.SIGTERM); err != nil {
		t.Fatalf("signal watchdog: %v", err)
	}
}
