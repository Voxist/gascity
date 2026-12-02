package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

// TestReapPhantomSessionBeadsMustScanTheSessionsStore executes the failure
// mode of handing the phantom reaper the WORK store on a city where
// [beads.classes.sessions] relocates session beads: the reaper lists
// type=session beads in whatever store it is given, finds none in the work
// store, and returns 0 with no error — phantom-asleep session beads silently
// accumulate in the relocated store and the reconciler keeps treating dead
// runtimes as live. Its sibling reapStaleSessionBeads was converted to
// cr.sessionsBeadStore().Store; the phantom reaper's two call sites in
// city_runtime.go were not.
func TestReapPhantomSessionBeadsMustScanTheSessionsStore(t *testing.T) {
	t.Parallel()

	// Relocated topology: session beads live ONLY in the sessions store.
	workStore := beads.NewMemStore()
	sessionsStore := beads.NewMemStore()
	if _, err := sessionsStore.Create(beads.Bead{
		Status: "open",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name": "phantom-1",
			"state":        "asleep",
		},
	}); err != nil {
		t.Fatalf("create phantom: %v", err)
	}
	sp := newPhantomTestProvider(nil, nil) // no live runtimes

	var stderr bytes.Buffer
	if got := reapPhantomSessionBeads(workStore, testSeatWork("", &config.City{}, workStore, nil), sp, newDrainTracker(), clock.Real{}, &stderr); got != 0 {
		t.Fatalf("work store unexpectedly reaped %d; fixture is mistargeted", got)
	}
	if got := reapPhantomSessionBeads(sessionsStore, testSeatWork("", &config.City{}, sessionsStore, nil), sp, newDrainTracker(), clock.Real{}, &stderr); got != 1 {
		t.Fatalf("sessions store reaped %d, want 1 — the phantom is invisible unless the reaper is handed the SESSIONS store", got)
	}
}

// TestPhantomReaperCallSitesUseSessionsStore is the wiring lock, in the same
// source-lock idiom as TestFrontDoorStoreFreeFilesStayStoreFree: every
// reapPhantomSessionBeads call in city_runtime.go must receive
// cr.sessionsBeadStore().Store — the store that follows a
// [beads.classes.sessions] relocation — matching every sibling
// session-lifecycle call (reapStaleSessionBeads, sweepProcessTableOrphans,
// cleanupDeadRuntimeSessionCorpses). At the default bd backend the two
// accessors are byte-identical, which is exactly why a wrong-store call site
// fails no functional test until a relocated city hits it in production.
func TestPhantomReaperCallSitesUseSessionsStore(t *testing.T) {
	t.Parallel()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	path := filepath.Join(filepath.Dir(currentFile), "city_runtime.go")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	calls := regexp.MustCompile(`reapPhantomSessionBeads\(([^,]+),`).FindAllStringSubmatch(string(data), -1)
	if len(calls) == 0 {
		t.Fatal("no reapPhantomSessionBeads call sites found in city_runtime.go; if the reaper moved, move this lock with it")
	}
	for _, m := range calls {
		arg := strings.TrimSpace(m[1])
		if arg != "cr.sessionsBeadStore().Store" {
			t.Errorf("reapPhantomSessionBeads receives %q in city_runtime.go, want cr.sessionsBeadStore().Store — "+
				"under [beads.classes.sessions] relocation any other store silently reaps nothing", arg)
		}
	}
}

// TestReapPhantomSessionBeadsKeepsAnOperatorWokenSession is ga-05vt3.50: an
// operator's suspend clears last_woke_at and stops the runtime, and the
// operator's wake moves the row back to asleep with an explicit wake request
// for the controller to start. Until that start stamps last_woke_at again the
// row matches every other phantom fact (asleep, never-woken marker empty, no
// runtime, not named), and a reaper pass in that window closed it: the wake
// answered 200 and the session the operator woke was gone. The wake goes
// through the real session store so the row is the one an operator's wake
// writes, not a hand-built approximation.
func TestReapPhantomSessionBeadsKeepsAnOperatorWokenSession(t *testing.T) {
	t.Parallel()

	store := beads.NewMemStore()
	created, err := store.Create(beads.Bead{
		Status: "open",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name": "worker-adhoc-1",
			"state":        "suspended",
			"sleep_reason": "user-hold",
		},
	})
	if err != nil {
		t.Fatalf("create suspended session: %v", err)
	}
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	if _, err := session.NewStore(beads.SessionStore{Store: store}).WakeSession(created.ID, now, session.WakeOpts{RejectClosed: true}); err != nil {
		t.Fatalf("WakeSession: %v", err)
	}
	woken, err := store.Get(created.ID)
	if err != nil {
		t.Fatalf("get woken session: %v", err)
	}
	// The fixture must be the window the reaper raced: asleep, no
	// last_woke_at, the wake pending. If the wake stops writing that row,
	// this test no longer exercises the race and must be re-aimed.
	if woken.Metadata["state"] != "asleep" || woken.Metadata["last_woke_at"] != "" || woken.Metadata["wake_request"] == "" {
		t.Fatalf("woken row = state %q last_woke_at %q wake_request %q; want asleep, empty, a pending wake",
			woken.Metadata["state"], woken.Metadata["last_woke_at"], woken.Metadata["wake_request"])
	}

	var stderr bytes.Buffer
	sp := newPhantomTestProvider(nil, nil) // the controller has not started it yet
	clk := &clock.Fake{Time: now.Add(time.Second)}
	if got := reapPhantomSessionBeads(store, testSeatWork("", &config.City{}, store, nil), sp, newDrainTracker(), clk, &stderr); got != 0 {
		t.Fatalf("reaped %d, want 0: a session with a pending wake request is waiting for its start, not a phantom; stderr=%q", got, stderr.String())
	}
	after, err := store.Get(created.ID)
	if err != nil {
		t.Fatalf("get after reap: %v", err)
	}
	if after.Status != "open" {
		t.Fatalf("woken session status = %q after the reaper pass, want open", after.Status)
	}
}
