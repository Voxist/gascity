package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// vc-ny00, asserted directly on the tick path rather than argued from its
// parts: with one store that cannot answer, orders for unaffected stores still
// dispatch — the dispatcher stays alive. The 2026-09-06 incident is the counterexample: dispatchOrders runs
// inside the single serial tick body, ahead of the session reconcile, and
// when the order-tracking sweep serialized behind a store that had stopped
// answering, every one of 20 checked cooldown orders went stale at once.
//
// The PARTS are established elsewhere — a timed-out bd call trips the scope's
// transport breaker (TestWedgedBackendTripsTheBreakerThroughTheRealRunner),
// and the sweep drops a degraded store
// (TestDegradedStoresAreDroppedFromTheTickSweep). This test asserts the
// CONCLUSION those parts are meant to add up to, on the
// real dispatchOrders path, because an argument that the tick cannot
// serialize is not the same as a demonstration that dispatch still fires.

// wedgedSweepStore is a store whose every read blocks until the test releases it.
// It stands in for the 2026-09-06 store: reachable, accepted the query, and
// never answered. If the vc-ny00 sweep filter fails to skip it, any sweep
// that touches it blocks the whole tick — which is precisely the failure
// under test, and shows up here as dispatchOrders never returning.
type wedgedSweepStore struct {
	beads.Store
	prefix  string
	release chan struct{}
	touched chan struct{}
}

func newWedgedSweepStore(prefix string) *wedgedSweepStore {
	return &wedgedSweepStore{
		Store:   beads.NewMemStore(),
		prefix:  prefix,
		release: make(chan struct{}),
		touched: make(chan struct{}, 64),
	}
}

func (s *wedgedSweepStore) IDPrefix() string { return s.prefix }

func (s *wedgedSweepStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	select {
	case s.touched <- struct{}{}:
	default:
	}
	<-s.release // never answers until the test says so
	return s.Store.List(q)
}

func (s *wedgedSweepStore) wasTouched() bool {
	select {
	case <-s.touched:
		return true
	default:
		return false
	}
}

func TestDegradedStoreDoesNotStallOrderDispatch(t *testing.T) {
	cityPath := writeBreakerTestCity(t, "")
	rigPath := t.TempDir()

	wedged := newWedgedSweepStore("vcnywedge")
	defer close(wedged.release) // unblock anything still parked at teardown

	// Earlier reads of this scope were killed at their deadline, so its
	// transport breaker is open before the tick runs.
	degradeScope(t, cityPath, rigPath)

	cfg := &config.City{}
	cfg.Rigs = []config.Rig{{Name: "wedgedrig", Path: rigPath, Prefix: "vcnywedge"}}

	od := &recordingOrderDispatcher{}
	cr := &CityRuntime{
		cfg:                 cfg,
		cityPath:            cityPath,
		cityName:            "test-city",
		logPrefix:           "gc start",
		stderr:              io.Discard,
		stdout:              io.Discard,
		od:                  od,
		standaloneCityStore: beads.NewMemStore(),
		standaloneRigStores: map[string]beads.Store{"wedgedrig": wedged},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		cr.dispatchOrders(context.Background(), cityPath)
	}()

	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("dispatchOrders never returned with one degraded store present — " +
			"the serial tick serialized behind a store that cannot answer. This is " +
			"the 2026-09-06 cliff: dispatchOrders runs inside the tick body, so a " +
			"sweep that blocks here takes order dispatch fleet-wide down with it.")
	}

	if !od.called.Load() {
		t.Fatal("the order dispatcher never ran; a degraded store must not stop " +
			"dispatch for the stores that are healthy (vc-ny00)")
	}
	if wedged.wasTouched() {
		t.Error("the degraded store was read during the tick; the sweep must " +
			"skip it outright rather than pay for a read that will not answer")
	}
}

// TestHealthyStoreStillDispatchesWhenNoStoreIsDegraded is the control: the
// same path with nothing degraded must still dispatch, so a passing result
// above cannot be produced by the dispatcher simply never being wired.
func TestHealthyStoreStillDispatchesWhenNoStoreIsDegraded(t *testing.T) {
	cityPath := writeBreakerTestCity(t, "")
	rigPath := t.TempDir()

	cfg := &config.City{}
	cfg.Rigs = []config.Rig{{Name: "healthyrig", Path: rigPath, Prefix: "vcnyok"}}

	od := &recordingOrderDispatcher{}
	cr := &CityRuntime{
		cfg:                 cfg,
		cityPath:            cityPath,
		cityName:            "test-city",
		logPrefix:           "gc start",
		stderr:              io.Discard,
		stdout:              io.Discard,
		od:                  od,
		standaloneCityStore: beads.NewMemStore(),
		standaloneRigStores: map[string]beads.Store{"healthyrig": newBreakerSweepScopeStore("vcnyok")},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		cr.dispatchOrders(context.Background(), cityPath)
	}()

	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("dispatchOrders did not return on an all-healthy city")
	}
	if !od.called.Load() {
		t.Fatal("the order dispatcher never ran on an all-healthy city")
	}
}
