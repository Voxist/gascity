//go:build unix

package pidutil

// These exercise the ps fallback and stage their conditions by shadowing ps on
// PATH. Windows never consults ps -- GetProcessTimes answers directly and
// always -- so the stub would change nothing and the 'unreadable identity'
// case cannot be staged this way there.
import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestPSStartTimeReturnsIdentity covers the new fallback's success path.
// ps -o lstart= works on linux too, so this runs on every platform — without
// it, no CI job ever executes a successful psStartTime.
func TestPSStartTimeReturnsIdentity(t *testing.T) {
	got, err := psStartTime(os.Getpid())
	if err != nil {
		t.Fatalf("psStartTime(self) on %s: %v", runtime.GOOS, err)
	}
	if strings.TrimSpace(got) == "" {
		t.Fatalf("psStartTime(self) on %s returned an empty identity", runtime.GOOS)
	}
}

// TestPSStartTimeIsBounded mirrors the other ps probes in this package: callers
// sit in a post-SIGKILL reap loop, so a hung ps must not stall them.
func TestPSStartTimeIsBounded(t *testing.T) {
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "ps"), []byte("#!/bin/sh\nexec sleep 10\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(ps): %v", err)
	}
	t.Setenv("PATH", strings.Join([]string{binDir, os.Getenv("PATH")}, string(os.PathListSeparator)))
	t.Setenv("GC_PIDUTIL_PS_TIMEOUT", "1s")

	start := time.Now()
	_, _ = psStartTime(os.Getpid())
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("psStartTime took %s, want a bounded timeout", elapsed)
	}
}

// TestProcStartTime_DistinguishesSameSecondStarts is the resolution claim,
// measured rather than asserted. It is the reason psStartTime is no longer the
// darwin mechanism: `ps -o lstart=` resolves to the second, so processes
// started inside one second are mutually indistinguishable to it, and a PID
// recycled within that second would compare equal to its predecessor.
func TestProcStartTime_DistinguishesSameSecondStarts(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("procStartTime is darwin-only")
	}

	const spawns = 12
	var pids []int
	for i := 0; i < spawns; i++ {
		pids = append(pids, spawnSleeper(t))
	}

	sysctlTokens := make(map[string]bool)
	psTokens := make(map[string]bool)
	for _, pid := range pids {
		token, ok := procStartTime(pid)
		if !ok {
			t.Fatalf("procStartTime(%d) could not read a start time", pid)
		}
		sysctlTokens[token] = true
		if psToken, err := psStartTime(pid); err == nil {
			psTokens[psToken] = true
		}
	}

	if len(sysctlTokens) != len(pids) {
		t.Fatalf("procStartTime produced %d distinct tokens for %d processes spawned back to back; every process must be distinguishable or a recycled PID can alias its predecessor", len(sysctlTokens), len(pids))
	}
	// Not an assertion about ps — just a guard that this test still demonstrates
	// a difference. If ps ever gained sub-second resolution the ordering in
	// StartTime would be worth revisiting.
	if len(psTokens) >= len(pids) {
		t.Logf("note: ps -o lstart= also distinguished all %d processes here; the resolution gap this test documents did not reproduce in this run", len(pids))
	} else {
		t.Logf("ps -o lstart= distinguished %d of %d processes; procStartTime distinguished all %d", len(psTokens), len(pids), len(pids))
	}
}
