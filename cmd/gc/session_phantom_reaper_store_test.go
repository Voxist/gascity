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

// TestReapPhantomSessionBeadsKeepsDormantAndWokenSessions drives the rows the
// session store's own writes leave asleep with last_woke_at cleared and no
// runtime, and requires the phantom reaper to keep each: a never-started row an
// operator suspended and woke (its start is pending), and a row that started
// once and then went through a reset handoff (it is dormant, not a phantom).
// Each fixture is checked against the shape the reaper reads, so a change to
// what those writes leave makes the test fail instead of silently passing.
func TestReapPhantomSessionBeadsKeepsDormantAndWokenSessions(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

	newRow := func(t *testing.T, store *beads.MemStore, meta map[string]string) string {
		t.Helper()
		created, err := store.Create(beads.Bead{
			Status:   "open",
			Type:     sessionBeadType,
			Labels:   []string{sessionBeadLabel},
			Metadata: meta,
		})
		if err != nil {
			t.Fatalf("create session row: %v", err)
		}
		return created.ID
	}
	expectKept := func(t *testing.T, store *beads.MemStore, id string) {
		t.Helper()
		row, err := store.Get(id)
		if err != nil {
			t.Fatalf("get row: %v", err)
		}
		if row.Metadata["state"] != "asleep" || row.Metadata["last_woke_at"] != "" {
			t.Fatalf("fixture row = state %q last_woke_at %q; want asleep with last_woke_at cleared, the shape the reaper reads",
				row.Metadata["state"], row.Metadata["last_woke_at"])
		}
		var stderr bytes.Buffer
		sp := newPhantomTestProvider(nil, nil) // no runtime is up
		clk := &clock.Fake{Time: now.Add(time.Minute)}
		if got := reapPhantomSessionBeads(store, testSeatWork("", &config.City{}, store, nil), sp, newDrainTracker(), clk, &stderr); got != 0 {
			t.Fatalf("reaped %d, want 0; stderr=%q", got, stderr.String())
		}
		after, err := store.Get(id)
		if err != nil {
			t.Fatalf("get row after reap: %v", err)
		}
		if after.Status != "open" {
			t.Fatalf("row status = %q after the reaper pass, want open", after.Status)
		}
	}

	t.Run("never_started_row_suspended_then_woken", func(t *testing.T) {
		t.Parallel()
		store := beads.NewMemStore()
		id := newRow(t, store, map[string]string{"session_name": "worker-adhoc-1", "state": "asleep"})
		sessions := session.NewStore(beads.SessionStore{Store: store})
		if _, err := sessions.OperatorSuspend(id, now); err != nil {
			t.Fatalf("OperatorSuspend: %v", err)
		}
		if _, err := sessions.WakeSession(id, now.Add(time.Second), session.WakeOpts{RejectClosed: true}); err != nil {
			t.Fatalf("WakeSession: %v", err)
		}
		row, err := store.Get(id)
		if err != nil {
			t.Fatalf("get woken row: %v", err)
		}
		if row.Metadata["wake_request"] != string(session.WakeCauseExplicit) || row.Metadata["creation_complete_at"] != "" || row.Metadata["awake_started_at"] != "" {
			t.Fatalf("woken row = wake_request %q creation_complete_at %q awake_started_at %q; want a pending explicit wake on a never-started row",
				row.Metadata["wake_request"], row.Metadata["creation_complete_at"], row.Metadata["awake_started_at"])
		}
		expectKept(t, store, id)
	})

	t.Run("started_row_after_reset_handoff", func(t *testing.T) {
		t.Parallel()
		store := beads.NewMemStore()
		id := newRow(t, store, map[string]string{
			"session_name": "worker-adhoc-2",
			"state":        "creating",
			"last_woke_at": now.Format(time.RFC3339),
		})
		if err := store.SetMetadataBatch(id, session.ConfirmStartedPatch(now)); err != nil {
			t.Fatalf("confirm start: %v", err)
		}
		// The reset handoff stops the runtime and parks the row asleep with
		// the restart patch, which clears last_woke_at and leaves no wake
		// request.
		handoff := session.RestartRequestPatch("", now.Add(time.Second))
		handoff["state"] = "asleep"
		if err := store.SetMetadataBatch(id, handoff); err != nil {
			t.Fatalf("reset handoff: %v", err)
		}
		row, err := store.Get(id)
		if err != nil {
			t.Fatalf("get reset row: %v", err)
		}
		if row.Metadata["wake_request"] != "" || row.Metadata["creation_complete_at"] == "" {
			t.Fatalf("reset row = wake_request %q creation_complete_at %q; want no wake request on a row that started once",
				row.Metadata["wake_request"], row.Metadata["creation_complete_at"])
		}
		expectKept(t, store, id)
	})
}
