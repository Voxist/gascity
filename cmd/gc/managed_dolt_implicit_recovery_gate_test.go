package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads/contract"
)

type gateSeams struct {
	liveness   controllerLiveness
	frozen     bool
	registered bool
	supervisor bool
	logs       int
}

func installGateSeams(t *testing.T, s *gateSeams) {
	t.Helper()
	resetLifecycleIntentForTest(t)
	oa, of, or, prevSupervisorAlive, ol := implicitRecoveryControllerLiveness, implicitRecoveryMigrationFrozen, implicitRecoveryRegistered, implicitRecoverySupervisorAlive, logImplicitRecoveryDenial
	implicitRecoveryControllerLiveness = func(string) controllerLiveness { return s.liveness }
	implicitRecoverySupervisorAlive = func() bool { return s.supervisor }
	implicitRecoveryMigrationFrozen = func(string) bool { return s.frozen }
	implicitRecoveryRegistered = func(string) bool { return s.registered }
	logImplicitRecoveryDenial = func(_, _, _ string) { s.logs++ }
	implicitRecoveryDenialMu.Lock()
	implicitRecoveryDenialLogged = map[string]time.Time{}
	implicitRecoveryDenialMu.Unlock()
	t.Cleanup(func() {
		implicitRecoveryControllerLiveness, implicitRecoveryMigrationFrozen, implicitRecoveryRegistered, implicitRecoverySupervisorAlive, logImplicitRecoveryDenial = oa, of, or, prevSupervisorAlive, ol
	})
}

func TestImplicitManagedDoltRecoveryCheck(t *testing.T) {
	tests := []struct {
		name       string
		seams      gateSeams
		intent     bool
		wantDenied bool
		wantText   string
	}{
		{name: "controller stopped denied unregistered", seams: gateSeams{liveness: controllerLivenessStopped}, wantDenied: true, wantText: "gc register /city && gc start"},
		{name: "controller stopped denied registered", seams: gateSeams{liveness: controllerLivenessStopped, registered: true}, wantDenied: true, wantText: "run gc start"},
		{name: "controller running permitted", seams: gateSeams{liveness: controllerLivenessRunning}},
		{name: "controller unknown permitted", seams: gateSeams{liveness: controllerLivenessUnknown}},
		{name: "stopped but registered with live supervisor permitted", seams: gateSeams{liveness: controllerLivenessStopped, registered: true, supervisor: true}},
		{name: "stopped unregistered with live supervisor denied", seams: gateSeams{liveness: controllerLivenessStopped, supervisor: true}, wantDenied: true, wantText: "city is stopped"},
		{name: "lifecycle intent permitted", seams: gateSeams{liveness: controllerLivenessStopped}, intent: true},
		{name: "frozen denied even with controller", seams: gateSeams{liveness: controllerLivenessRunning, frozen: true}, wantDenied: true, wantText: "MIGRATION-FREEZE"},
		{name: "frozen denied even with intent", seams: gateSeams{liveness: controllerLivenessStopped, frozen: true}, intent: true, wantDenied: true, wantText: "MIGRATION-FREEZE"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.seams
			installGateSeams(t, &s)
			if tc.intent {
				declareLifecycleIntent()
			}
			err := implicitManagedDoltRecoveryCheck("/city")
			if !tc.wantDenied {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			var denied *implicitRecoveryDeniedError
			if !errors.As(err, &denied) {
				t.Fatalf("err = %v, want *implicitRecoveryDeniedError", err)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("err = %q, want it to contain %q", err, tc.wantText)
			}
		})
	}
}

func TestImplicitRecoveryDenialLoggedOncePerCityAndReason(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessStopped}
	installGateSeams(t, s)
	for i := 0; i < 5; i++ {
		_ = implicitManagedDoltRecoveryCheck("/city")
	}
	if s.logs != 1 {
		t.Fatalf("logs = %d, want 1", s.logs)
	}
	_ = implicitManagedDoltRecoveryCheck("/other")
	if s.logs != 2 {
		t.Fatalf("logs = %d after a second city, want 2", s.logs)
	}
}

// The denied recover must not reach the provider script: a spy script is
// installed where the runner would execute it.
func TestRecoverManagedBDCommandDeniedDoesNotRunProviderScript(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessStopped}
	installGateSeams(t, s)
	city := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	script := gcBeadsBdScriptPath(city)
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := recoverManagedBDCommand(city)
	if !errors.Is(err, errManagedDoltRecoverDeclined) {
		t.Fatalf("err = %v, want errManagedDoltRecoverDeclined", err)
	}
	var denied *implicitRecoveryDeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("err = %v, want it to wrap the denial", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("provider script was invoked on a denied recovery")
	}
}

func TestResolvedRuntimeCityDoltTargetDeniedForStoppedCity(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessStopped}
	installGateSeams(t, s)
	configureIsolatedRuntimeEnv(t)
	cityPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte("[workspace]\nname = \"demo\"\n\n[beads]\nprovider = \"file\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cityPath, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "config.yaml"), []byte("issue_prefix: demo\ngc.endpoint_origin: managed_city\ngc.endpoint_status: verified\ndolt.auto-start: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeReachableProviderManagedDoltState(t, cityPath)

	_, ok, err := resolvedRuntimeCityDoltTarget(cityPath, true)
	var denied *implicitRecoveryDeniedError
	if ok || !errors.As(err, &denied) {
		t.Fatalf("resolvedRuntimeCityDoltTarget() ok=%v err=%v, want the stopped-city denial", ok, err)
	}

	declareLifecycleIntent()
	_, _, err = resolvedRuntimeCityDoltTarget(cityPath, true)
	if errors.As(err, &denied) {
		t.Fatalf("with lifecycle intent the denial must not apply, got %v", err)
	}
}

// writeUnmanagedExternalCity builds a city bound directly to an operator's
// loopback Dolt server (provider-owned direct/external) whose bd config.yaml
// names no endpoint, as the fork bd writes it, so its target resolution falls
// through to the recovery step. rigPath is the city's one configured rig.
func writeUnmanagedExternalCity(t *testing.T, rigPath func(city string) string) string {
	t.Helper()
	city := normalizePathForCompare(t.TempDir())
	writeDirectExternalCityOnLoopback(t, city, rigPath(city))
	if err := os.WriteFile(filepath.Join(city, ".beads", "config.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return city
}

func defaultFixtureRig(city string) string { return filepath.Join(city, "rigs", "hv") }

// countCityTargetHealth replaces the city-target resolution's health and
// recovery call and counts its calls.
func countCityTargetHealth(t *testing.T) *int {
	t.Helper()
	calls := 0
	prev := cityTargetHealthOverride
	cityTargetHealthOverride = func(context.Context, string, bool) error {
		calls++
		return nil
	}
	t.Cleanup(func() { cityTargetHealthOverride = prev })
	return &calls
}

// The gate is on managed-Dolt recovery. A city bound directly to an operator's
// server, whose Dolt lifecycle gc does not own, has none to revive: its target
// resolution answers "no gc target" (bd dials its own recorded binding) and
// runs no health or recovery at all, rather than refusing on a stopped
// controller (ga-05vt3.36).
func TestResolvedRuntimeCityDoltTargetNotGatedForADoltGCDoesNotRun(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessStopped}
	installGateSeams(t, s)
	configureIsolatedRuntimeEnv(t)
	health := countCityTargetHealth(t)
	city := writeUnmanagedExternalCity(t, defaultFixtureRig)
	if managed, err := managedDoltLifecycleOwned(city); err != nil || managed {
		t.Fatalf("managedDoltLifecycleOwned = %v, %v; want false for a city bound to an operator's server", managed, err)
	}

	target, ok, err := resolvedRuntimeCityDoltTarget(city, true)
	if err != nil || ok || target != (contract.DoltConnectionTarget{}) {
		t.Fatalf("resolvedRuntimeCityDoltTarget() = %+v, %v, %v; want no gc target and no error", target, ok, err)
	}
	if *health != 0 {
		t.Fatalf("health/recovery ran %d time(s) for a city whose Dolt gc does not run", *health)
	}
}

// MIGRATION-FREEZE denies whatever the city is (the gate's contract, which gc
// stop relies on): skipping recovery for a city gc does not run Dolt for
// comes after the freeze check, not before it.
func TestResolvedRuntimeCityDoltTargetFreezeDeniesAnUnmanagedExternalCity(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessRunning, frozen: true}
	installGateSeams(t, s)
	configureIsolatedRuntimeEnv(t)
	countCityTargetHealth(t)
	city := writeUnmanagedExternalCity(t, defaultFixtureRig)

	_, _, err := resolvedRuntimeCityDoltTarget(city, true)
	if !isMigrationFreezeDenial(err) {
		t.Fatalf("resolvedRuntimeCityDoltTarget() err = %v, want the MIGRATION-FREEZE denial", err)
	}
}

// A stopped city gc runs no Dolt for may still carry a provider-owned rig, and
// the health call would recover that rig (recoverUnhealthyProviderOwnedScopes),
// starting bd's proxied server and its Dolt: exactly what the gate forbids for
// a stopped city (ga-lc97s). Resolving the city's target must not run it.
func TestResolvedRuntimeCityDoltTargetDoesNotRecoverAProviderOwnedRigOfAStoppedExternalCity(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessStopped}
	installGateSeams(t, s)
	configureIsolatedRuntimeEnv(t)
	health := countCityTargetHealth(t)
	city := writeUnmanagedExternalCity(t, defaultFixtureRig)
	rig := defaultFixtureRig(city)
	writeBdOwnedProxiedScope(t, rig, "hv")
	journalCityScopeOwnership(t, city, rig, providerScopeIntent{Transport: "proxied", Target: "local"})
	if owned, err := hasProviderOwnedRigScope(city, "health"); err != nil || !owned {
		t.Fatalf("hasProviderOwnedRigScope = %v, %v; want a provider-owned rig", owned, err)
	}

	if _, _, err := resolvedRuntimeCityDoltTarget(city, true); err != nil {
		t.Fatalf("resolvedRuntimeCityDoltTarget(): %v", err)
	}
	if *health != 0 {
		t.Fatalf("health/recovery ran %d time(s) for a stopped city: it would recover the provider-owned rig", *health)
	}
}

// An ownership that cannot be classified is not evidence that gc runs no Dolt
// for the city, so the resolution stays gated and a stopped city refuses.
func TestResolvedRuntimeCityDoltTargetStaysGatedWhenOwnershipCannotBeRead(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessStopped}
	installGateSeams(t, s)
	configureIsolatedRuntimeEnv(t)
	health := countCityTargetHealth(t)
	city := writeUnmanagedExternalCity(t, defaultFixtureRig)
	journal := filepath.Join(city, ".gc", "scope-ownership.json")
	if err := os.Chmod(journal, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(journal, 0o600) })
	if _, err := managedDoltLifecycleOwned(city); err == nil {
		t.Fatal("managedDoltLifecycleOwned read an unreadable ownership journal")
	}

	_, _, err := resolvedRuntimeCityDoltTarget(city, true)
	var denied *implicitRecoveryDeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("resolvedRuntimeCityDoltTarget() err = %v, want the stopped-city denial", err)
	}
	if *health != 0 {
		t.Fatalf("health/recovery ran %d time(s) past a denial", *health)
	}
}

func TestExplicitLifecycleEntryPointsDeclareIntent(t *testing.T) {
	city := t.TempDir()
	resetLifecycleIntentForTest(t)
	if lifecycleIntent.Load() {
		t.Fatal("intent set before any lifecycle call")
	}
	_ = healthBeadsProvider(city)
	if !lifecycleIntent.Load() {
		t.Fatal("healthBeadsProvider (gc beads health, gc start) did not declare lifecycle intent")
	}
}

func TestProbeControllerLivenessWithNoSocketIsStopped(t *testing.T) {
	if got := probeControllerLiveness(shortSocketTempDir(t, "gc-lv-")); got != controllerLivenessStopped {
		t.Fatalf("liveness = %v, want stopped", got)
	}
}

type controllerTimeoutNetError struct{}

func (controllerTimeoutNetError) Error() string   { return "i/o timeout" }
func (controllerTimeoutNetError) Timeout() bool   { return true }
func (controllerTimeoutNetError) Temporary() bool { return true }

// Only a refused connection or a missing socket confirms a stop: a slow or
// otherwise failing controller must read as unknown so a starved host is never
// mistaken for a stopped city.
func TestClassifyControllerPingErrorIsThreeValued(t *testing.T) {
	unavailable := func(err error) error {
		return controllerCommandError{op: "connecting to controller", err: err, unavailable: true}
	}
	tests := []struct {
		name string
		err  error
		want controllerLiveness
	}{
		{"answered", nil, controllerLivenessRunning},
		{"connection refused (stale socket)", unavailable(&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), controllerLivenessStopped},
		{"missing socket", unavailable(&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ENOENT)}), controllerLivenessStopped},
		{"dial timeout", unavailable(&net.OpError{Op: "dial", Err: controllerTimeoutNetError{}}), controllerLivenessUnknown},
		{"read timeout", controllerCommandError{op: "reading response", err: controllerTimeoutNetError{}, unresponsive: true}, controllerLivenessUnknown},
		{"write failure", errors.New("sending command: broken pipe"), controllerLivenessUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyControllerPingError(tc.err); got != tc.want {
				t.Fatalf("classify = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestImplicitRecoveryDenialIsLoggedAgainAfterInterval(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessStopped}
	installGateSeams(t, s)
	now := time.Now()
	orig := implicitRecoveryNow
	implicitRecoveryNow = func() time.Time { return now }
	t.Cleanup(func() { implicitRecoveryNow = orig })
	_ = implicitManagedDoltRecoveryCheck("/city")
	now = now.Add(implicitRecoveryDenialLogInterval - time.Second)
	_ = implicitManagedDoltRecoveryCheck("/city")
	if s.logs != 1 {
		t.Fatalf("logs = %d inside the interval, want 1", s.logs)
	}
	now = now.Add(2 * time.Second)
	_ = implicitManagedDoltRecoveryCheck("/city")
	if s.logs != 2 {
		t.Fatalf("logs = %d after the interval, want 2", s.logs)
	}
}

func TestRecoverManagedBDCommandForScopeDeniesFrozenRigScope(t *testing.T) {
	s := &gateSeams{liveness: controllerLivenessRunning}
	installGateSeams(t, s)
	frozenScope := "/rig/outside/city"
	implicitRecoveryMigrationFrozen = func(dir string) bool { return dir == frozenScope }
	err := recoverManagedBDCommandForScope(t.TempDir(), frozenScope)
	if !errors.Is(err, errManagedDoltRecoverDeclined) || !strings.Contains(err.Error(), "MIGRATION-FREEZE") {
		t.Fatalf("err = %v, want a declined MIGRATION-FREEZE denial", err)
	}
}

// The non-test callers of the lifecycle-intent surface are pinned. A new caller
// of any of these on a store-open or doctor path would silently grant lifecycle
// intent to every ordinary command that reaches it.
func TestLifecycleIntentCallSiteSetIsPinned(t *testing.T) {
	watched := map[string]bool{
		"ensureBeadsProvider":       true,
		"healthBeadsProvider":       true,
		"startManagedDoltProcess":   true,
		"recoverManagedDoltProcess": true,
		"declareLifecycleIntent":    true,
	}
	want := map[string]bool{
		"beads_provider_lifecycle.go:var initDirIfReadyEnsureBeadsProvider":    true,
		"beads_provider_lifecycle.go:var startBeadsLifecycleEnsureProvider":    true,
		"beads_provider_lifecycle.go:startBeadsLifecycleResolvingCityDatabase": true,
		"beads_provider_lifecycle.go:ensureBeadsProvider":                      true,
		"beads_provider_lifecycle.go:healthBeadsProvider":                      true,
		"cmd_beads.go:doBeadsHealth":                                           true,
		"cmd_start.go:doStartStandalone":                                       true,
		"cmd_supervisor.go:runSupervisor":                                      true,
		"city_runtime.go:healthBeadsProviderForPreflight":                      true,
		"cmd_supervisor.go:prepareCityForSupervisor":                           true,
		"cmd_dolt_state.go:newDoltStateCmd":                                    true,
		"controller.go:runController":                                          true,
		"dolt_recover_managed.go:recoverManagedDoltProcess":                    true,
		"dolt_start_managed.go:startManagedDoltProcess":                        true,
		// gc stop is lifecycle work: with no controller serving the city it
		// revives the store to list interrupted starts (upstream's intent),
		// and shutdownBeadsProviderForStop takes it back down. Reached only
		// from cmdStop, that is `gc stop` and `gc restart`.
		"cmd_stop.go:stopCityWithoutControllerForStop": true,
		// The storage maintenance window (upstream S5-B) starts the provider
		// it needs for an explicit operator verb (gc storage migrate,
		// snapshot, restore, repair-sequence, rig import), under the
		// controller lock, and stops it again when the window closes.
		"storage_maintenance.go:var migrationWindowStartProvider": true,
	}
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "managed_dolt_implicit_recovery_gate.go" {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		scan := func(owner string, node ast.Node, self *ast.Ident) {
			ast.Inspect(node, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && watched[id.Name] && id != self {
					got[name+":"+owner] = true
				}
				return true
			})
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				scan(d.Name.Name, d, d.Name)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						scan("var "+vs.Names[0].Name, vs, nil)
					}
				}
			}
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("unexpected caller of the lifecycle-intent surface: %s (if it is a genuine lifecycle entry point add it to this allowlist; otherwise route it away from ensureBeadsProvider/healthBeadsProvider/startManagedDoltProcess/recoverManagedDoltProcess)", k)
		}
	}
	for k := range want {
		if !got[k] {
			t.Errorf("allowlisted caller no longer present: %s", k)
		}
	}
}

// Only the freeze denial, however deeply wrapped, lets gc stop skip its check
// of rows left creating; the stopped-city denial and any other store error
// must still leave the stop unconfirmed.
func TestIsMigrationFreezeDenialMatchesOnlyTheFreeze(t *testing.T) {
	frozen := &implicitRecoveryDeniedError{cityPath: "/city", reason: implicitRecoveryFreezeReason, next: "clear"}
	stopped := &implicitRecoveryDeniedError{cityPath: "/city", reason: "city is stopped", next: "run gc start"}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "freeze", err: frozen, want: true},
		{name: "wrapped freeze", err: fmt.Errorf("listing session beads: %w", fmt.Errorf("bd list: %w", frozen)), want: true},
		{name: "stopped city", err: fmt.Errorf("bd list: %w", stopped)},
		{name: "other store error", err: errors.New("bd list: connection refused")},
		{name: "nil", err: nil},
	} {
		if got := isMigrationFreezeDenial(tc.err); got != tc.want {
			t.Errorf("%s: isMigrationFreezeDenial = %v, want %v", tc.name, got, tc.want)
		}
	}
}
