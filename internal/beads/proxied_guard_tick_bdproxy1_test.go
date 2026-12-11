package beads

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beads/proxyendpoint"
)

// TestProxiedGuardTickReadsABDPROXY1RecordThroughTheHandshake pins the guard's
// cursor re-read, the one production caller of the raw proxyendpoint.Probe
// primitive, on a record carrying the data-auth marker. Upstream declines the
// read there, because its gc cannot perform bd's BDPROXY1 handshake. This fork
// can: the re-read dials with DefaultProbeIO under pin.Root(), which goes
// through beadslib.DialProxyData (the Voxist/beads bridge, beads#8412), so a
// marked record on the pinned generation is read and held like any other, and
// the marker alone never demotes the store. checkGeneration still declines a
// marked record when the pin carries no root, since that read could only be a
// plain MySQL session; Admit always pins a root, so this fixture cannot reach
// that branch.
func TestProxiedGuardTickReadsABDPROXY1RecordThroughTheHandshake(t *testing.T) {
	f := newGuardFixture(t)
	f.start()

	if step := f.tick(); step != proxiedGuardHeld {
		t.Fatalf("an unmarked pinned record reported %s, want held", step)
	}
	if f.cursorReads != 1 {
		t.Fatalf("cursor reads = %d after one held tick, want 1", f.cursorReads)
	}

	f.admitted.corrupt(func(r *proxyendpoint.Record) { r.ControlProto = 1 })
	if step := f.tick(); step != proxiedGuardHeld {
		t.Fatalf("a marked record on the pinned generation reported %s, want held (the re-read dials through the handshake)", step)
	}
	if f.cursorReads != 2 {
		t.Fatalf("cursor reads = %d, want 2: the marked record was not read", f.cursorReads)
	}
	if f.store.Demoted() {
		t.Fatal("a marked record demoted the store; the marker is not evidence the schema moved")
	}
}
