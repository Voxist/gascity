//go:build !unix

package main

import "testing"

// assertManagedDoltWatchdogLeadsOwnSession needs POSIX sessions; the tests
// that call it skip off Unix before reaching it.
func assertManagedDoltWatchdogLeadsOwnSession(t *testing.T, _, _ int) {
	t.Helper()
	t.Fatal("POSIX process semantics required")
}

// signalManagedDoltWatchdogTerm needs POSIX signals; the tests that call it
// skip off Unix before reaching it.
func signalManagedDoltWatchdogTerm(t *testing.T, _ int) {
	t.Helper()
	t.Fatal("POSIX process semantics required")
}
