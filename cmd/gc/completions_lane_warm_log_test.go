package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/executionevent"
)

// TestCompletionsSweepLogsWhyTheWarmFailed: the warm-failure line used to say
// only that it failed and when it would retry. A lane that backs off forever
// without naming the cause is indistinguishable from a transient blip; the
// error has to be on the line.
func TestCompletionsSweepLogsWhyTheWarmFailed(t *testing.T) {
	var stderr bytes.Buffer
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		eventProv:     events.NewFailFake(),
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &stderr}

	result := cr.runCompletionsSweepChunk(&executionevent.CompletionBackstop{}, cr.completionsLaneOf(), backstopReasonCadence)
	if !result.WarmFailed {
		t.Fatalf("result = %+v, want WarmFailed over an unreadable journal", result)
	}
	got := stderr.String()
	if !strings.Contains(got, "completions sweep: journal warm failed: ") || !strings.Contains(got, result.WarmErr.Error()) {
		t.Fatalf("warm failure logged %q, want the error %q on the line", got, result.WarmErr)
	}
}

// writeTruncatedJournalArchive writes, in dir, a canonically named rotation
// archive whose gzip stream is cut off half-way, and returns its name.
func writeTruncatedJournalArchive(t *testing.T, dir string) string {
	t.Helper()
	name := "events.jsonl.archive-20261024T194703Z-seq-1-300.gz"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for seq := 1; seq <= 300; seq++ {
		if _, err := fmt.Fprintf(gz, `{"seq":%d,"type":"order.fired","ts":"2026-10-24T19:00:00Z","actor":"test","subject":"%s"}`+"\n", seq, strings.Repeat("y", 64)); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("write truncated archive: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes()[:buf.Len()/2], 0o644); err != nil {
		t.Fatalf("write truncated archive: %v", err)
	}
	return name
}

// TestCompletionsSweepNamesASkippedArchive: a truncated archive no longer fails
// the warm, so the only trace it leaves is the warning. It must reach the log,
// or the archive is silently missing from the record.
func TestCompletionsSweepNamesASkippedArchive(t *testing.T) {
	dir := t.TempDir()
	name := writeTruncatedJournalArchive(t, dir)
	journal, err := events.NewFileRecorder(filepath.Join(dir, "events.jsonl"), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("NewFileRecorder: %v", err)
	}
	t.Cleanup(func() { _ = journal.Close() })

	var stderr bytes.Buffer
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		eventProv:     journal,
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &stderr}

	result := cr.runCompletionsSweepChunk(&executionevent.CompletionBackstop{}, cr.completionsLaneOf(), backstopReasonStartup)
	if result.WarmFailed {
		t.Fatalf("warm failed over one truncated archive (err=%v); it must be skipped", result.WarmErr)
	}
	got := stderr.String()
	if !strings.Contains(got, "completions sweep: journal warm: ") || !strings.Contains(got, name) {
		t.Fatalf("sweep logged %q, want a warm warning naming %s", got, name)
	}
	if !strings.Contains(got, "completions sweep: reason=startup converged") {
		t.Fatalf("sweep logged %q, want the completion line: the chunk still ran", got)
	}
}

// TestCompletionsDeltaNamesASkippedArchive: the tick's delta pass warms its own
// index over the same journal, so a truncated archive degrades that record
// too. Its warning must reach the log, as the sweep's does.
func TestCompletionsDeltaNamesASkippedArchive(t *testing.T) {
	dir := t.TempDir()
	name := writeTruncatedJournalArchive(t, dir)
	journal, err := events.NewFileRecorder(filepath.Join(dir, "events.jsonl"), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("NewFileRecorder: %v", err)
	}
	t.Cleanup(func() { _ = journal.Close() })

	var stderr bytes.Buffer
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		eventProv:     journal,
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &stderr}
	cr.completionsLaneOf().observe(events.Event{Type: events.ExecutionStepCompleted, RunID: "gcg-named"})

	cr.tickReconcileExecutionCompletions(&tickPass{})
	if got := stderr.String(); !strings.Contains(got, "completions delta: journal warm: ") || !strings.Contains(got, name) {
		t.Fatalf("delta pass logged %q, want a warm warning naming %s", got, name)
	}
}

// TestCompletionsDeltaLogsAWarmFailureOnceAndItsRecovery: a delta pass whose
// index cannot warm visits nothing, and that has to be said, but the tick
// retries on every pass that names a root, so the failure is named once (and
// again only if the error changes) and its recovery once.
func TestCompletionsDeltaLogsAWarmFailureOnceAndItsRecovery(t *testing.T) {
	var stderr bytes.Buffer
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		eventProv:     events.NewFailFake(),
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &stderr}
	tick := func() {
		cr.completionsLaneOf().observe(events.Event{Type: events.ExecutionStepCompleted, RunID: "gcg-named"})
		cr.tickReconcileExecutionCompletions(&tickPass{})
	}

	tick()
	tick()
	if n := strings.Count(stderr.String(), "completions delta: journal warm failed: "); n != 1 {
		t.Fatalf("two failing ticks logged the warm failure %d time(s), want 1; stderr=%q", n, stderr.String())
	}

	cs.eventProv = events.NewFake()
	tick()
	tick()
	if n := strings.Count(stderr.String(), "completions delta: journal warm recovered"); n != 1 {
		t.Fatalf("two healthy ticks after a failure logged the recovery %d time(s), want 1; stderr=%q", n, stderr.String())
	}
}

// TestCompletionsSweepWarmFailureDoesNotLogItsWarnings: an unreadable journal
// fills both the warm warnings (the head read failed) and the warm failure. The
// failure line covers the chunk, so the warnings are not logged next to it, as
// the delta pass does.
func TestCompletionsSweepWarmFailureDoesNotLogItsWarnings(t *testing.T) {
	var stderr bytes.Buffer
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		eventProv:     events.NewFailFake(),
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &stderr}

	result := cr.runCompletionsSweepChunk(&executionevent.CompletionBackstop{}, cr.completionsLaneOf(), backstopReasonCadence)
	if !result.WarmFailed || len(result.WarmWarnings) == 0 {
		t.Fatalf("result = %+v, want WarmFailed carrying a warm warning", result)
	}
	got := stderr.String()
	if !strings.Contains(got, "completions sweep: journal warm failed: ") {
		t.Fatalf("sweep logged %q, want the warm failure line", got)
	}
	if strings.Contains(got, "completions sweep: journal warm: ") {
		t.Fatalf("sweep logged %q, want no warm warning beside the failure", got)
	}
}

// TestCompletionsDeltaNoRecoveryWhenNothingWarmed: a tick that names roots but
// has no event provider returns before warming, so it must not report a
// recorded warm failure as recovered. A later real warm still does, once.
func TestCompletionsDeltaNoRecoveryWhenNothingWarmed(t *testing.T) {
	var stderr bytes.Buffer
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		eventProv:     events.NewFailFake(),
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &stderr}
	tick := func() {
		cr.completionsLaneOf().observe(events.Event{Type: events.ExecutionStepCompleted, RunID: "gcg-named"})
		cr.tickReconcileExecutionCompletions(&tickPass{})
	}

	tick()
	if n := strings.Count(stderr.String(), "completions delta: journal warm failed: "); n != 1 {
		t.Fatalf("failing tick logged the warm failure %d time(s), want 1; stderr=%q", n, stderr.String())
	}

	cs.eventProv = nil
	tick()
	if strings.Contains(stderr.String(), "journal warm recovered") {
		t.Fatalf("a tick that warmed nothing logged a recovery; stderr=%q", stderr.String())
	}

	cs.eventProv = events.NewFake()
	tick()
	tick()
	if n := strings.Count(stderr.String(), "completions delta: journal warm recovered"); n != 1 {
		t.Fatalf("real warm after the failure logged the recovery %d time(s), want 1; stderr=%q", n, stderr.String())
	}
}
