package main

import (
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// TestHealStatePatchWithRollbackInfoFailedProbeContract is a contract test for
// healStatePatchWithRollbackInfo: when it is told the liveness probe did not
// complete (observed=false), it must heal nothing. The observed flag comes from
// the real probe (workerSessionTargetRunningWithConfig over a stub provider
// whose ObserveLivenessWithError fails), not from a hand-built RuntimeFacts.
//
// Production does not reach the not-observed projection through a failed
// probe, and this test does not claim it does: in
// cmd/gc/session_reconciler.go's orphan path
// (the `if !desired` block) the reconciler runs
// `if livenessErr != nil { ...; continue }` (session_reconciler.go:2436)
// before its heal call, healStateWithRollbackInfo at session_reconciler.go:2671,
// so that call always passes observed=true; the other heal call passes a
// literal true. This test drives the heal function directly and pins only its
// own behavior, for any future caller that passes observed=false; it does not
// meet ADR-0096 D6's criterion of a production path shown to produce the
// not-observed projection.
//
// The chain under test, with no test-side RuntimeFacts or LifecycleInput:
//
//	a stub provider whose ObserveLivenessWithError never completes
//	  -> workerSessionTargetRunningWithConfig (the reconciler's liveness probe)
//	  -> healStatePatchWithRollbackInfo with observed = livenessErr == nil
//	  -> sessionpkg.ProjectLifecycle (internal; projectRuntimeProjection's
//	     not-observed branch)
//
// The far end is the heal batch, the only thing healStatePatchWithRollbackInfo
// exposes. The not-observed branch returns (RuntimeProjectionUnknown, compat,
// false), the current state unchanged, so the batch is nil. The confirmed-dead
// contrast case shows the nil batch comes from observed=false and not from the
// fixture's other inputs: same Info, same alive=false, only the probe's
// completion differs, and that case heals to asleep.
func TestHealStatePatchWithRollbackInfoFailedProbeContract(t *testing.T) {
	const target = "worker-heal-contract-probe"
	clk := &clock.Fake{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	info := sessiontest.InfoFromMeta(t, map[string]string{
		"session_name": target,
		"state":        "active",
	})

	t.Run("stubbed non-completing probe yields NOT-OBSERVED and a fail-closed no-op heal", func(t *testing.T) {
		stub := &nonCompletingLivenessProvider{Fake: runtime.NewFake()}
		alive, livenessErr := workerSessionTargetRunningWithConfig("", nil, stub, nil, target)
		if livenessErr == nil {
			t.Fatalf("stubbed probe returned no error — the stub itself is broken, this run proves nothing")
		}

		// observed is derived from the probe's error, never hand-set to false.
		// The reconciler never gets here with this error: it continues at
		// session_reconciler.go:2436 before its heal call.
		observed := livenessErr == nil
		batch := healStatePatchWithRollbackInfo(info, alive, observed, clk, 5*time.Minute, true)
		if batch != nil {
			t.Fatalf("heal batch = %v, want nil — an unobserved runtime must fail closed (no destructive heal), per projectRuntimeProjection's not-observed branch returning the unchanged current state", batch)
		}
	})

	t.Run("contrast: a completing probe confirming the runtime is gone DOES heal to asleep", func(t *testing.T) {
		healthy := runtime.NewFake() // target was never Start()ed: IsRunning/liveness report false, no error.
		alive, livenessErr := workerSessionTargetRunningWithConfig("", nil, healthy, nil, target)
		if livenessErr != nil {
			t.Fatalf("healthy probe returned an error: %v — the contrast case must observe successfully", livenessErr)
		}
		if alive {
			t.Fatalf("alive = true for a session that was never started")
		}

		observed := livenessErr == nil
		batch := healStatePatchWithRollbackInfo(info, alive, observed, clk, 5*time.Minute, true)
		if batch["state"] != string(sessionpkg.StateAsleep) {
			t.Fatalf("heal batch state = %q, want %q — a CONFIRMED-dead runtime (observed=true) must still heal normally; this is the control that proves the nil batch above is attributable to observed=false, not to some other difference in the fixture", batch["state"], sessionpkg.StateAsleep)
		}
	})
}

// nonCompletingLivenessProvider's ObserveLivenessWithError always returns an
// error, modeling a probe that could not complete (transport failure, process
// exec error, etc.) rather than one that completed and found nothing running.
// It is distinct from a healthy probe's negative answer, and it is what
// workerSessionTargetRunningWithConfig surfaces as a non-nil error.
type nonCompletingLivenessProvider struct {
	*runtime.Fake
}

func (p *nonCompletingLivenessProvider) ObserveLivenessWithError(_ string, _ []string) (runtime.Liveness, error) {
	return runtime.Liveness{}, runtime.ErrRuntimeUnavailable
}
