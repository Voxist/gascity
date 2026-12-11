package doctor

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/proxyendpoint"
)

// markProxiedScope rewrites the fixture's proxy.pid with beads v1.4.0's
// control_proto marker (1), in bd's own field spelling.
func markProxiedScope(t *testing.T, fixture proxiedScopeFixture) proxiedScopeFixture {
	t.Helper()
	const controlProto = 1
	fixture.record.ControlProto = controlProto
	body, err := json.Marshal(fixture.record)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"control_proto":`+strconv.Itoa(controlProto)) {
		t.Fatalf("record %s does not carry bd's control_proto spelling", body)
	}
	if err := os.WriteFile(proxyendpoint.PIDPath(fixture.root), body, 0o600); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// TestBeadsStorePayloadProbesABDPROXY1ProxyThroughTheHandshake is the fork's
// doctor row for a live proxy whose record carries control_proto. Its data
// port accepts only bd's BDPROXY1 handshake, and this fork's gc can complete
// it: proxyendpoint.ProbeEndpoint dials through the Voxist/beads bridge
// (beadslib.DialProxyData) under the proxy root, so the doctor probes a marked
// proxy as it probes an unmarked one and reports its cursors. Upstream, whose
// gc cannot cross the handshake, reports a marked proxy unprobed instead.
func TestBeadsStorePayloadProbesABDPROXY1ProxyThroughTheHandshake(t *testing.T) {
	scope := t.TempDir()
	fixture := writeProxiedScope(t, scope, `{"root_path":"dolt","idle_timeout":-1}`, 6101, 45700)
	fixture = markProxiedScope(t, fixture)
	stubProxyProcess(t, fixture, "-1ns")
	probes := 0
	stubProbe(t, proxyendpoint.ProbeResult{
		Outcome: proxyendpoint.ProbeServed,
		Cursors: proxyendpoint.Cursors{Main: 66, Ignored: 26},
	}, &probes)

	payload := newBeadsStorePayload(scope, proxiedTarget(), beadsStoreDiagnostic{
		Store:         beads.BeadsStoreNameBdStore,
		PreflightGate: beads.BeadsGateProxiedProvider,
	})
	ep := payload.Endpoint
	if ep == nil {
		t.Fatal("a bd-owned proxied scope reported no endpoint")
	}
	if probes != 1 {
		t.Fatalf("probes = %d, want 1: a marked live proxy is probed through the handshake", probes)
	}
	if ep.Verdict != "live" {
		t.Errorf("verdict = %q, want live (%s)", ep.Verdict, ep.Detail)
	}
	if ep.Probe != "served" || ep.Cursors == nil {
		t.Fatalf("probe = %q cursors = %v, want served with cursors", ep.Probe, ep.Cursors)
	}
	if ep.ControlProto != 1 {
		t.Errorf("control_proto = %d, want 1", ep.ControlProto)
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"control_proto":1`) {
		t.Errorf("payload JSON has no control_proto: %s", encoded)
	}
	if !strings.Contains(string(encoded), `"probe":"served"`) {
		t.Errorf("payload JSON carries no served probe for a probed endpoint: %s", encoded)
	}
}

// TestBeadsStorePayloadStillProbesAnUnmarkedProxy is the regression row: a bd
// 1.3.x proxy (no control_proto) serves plain MySQL and keeps today's probe.
func TestBeadsStorePayloadStillProbesAnUnmarkedProxy(t *testing.T) {
	scope := t.TempDir()
	fixture := writeProxiedScope(t, scope, `{"root_path":"dolt","idle_timeout":-1}`, 6102, 45710)
	stubProxyProcess(t, fixture, "-1ns")
	probes := 0
	stubProbe(t, proxyendpoint.ProbeResult{
		Outcome: proxyendpoint.ProbeServed,
		Cursors: proxyendpoint.Cursors{Main: 66, Ignored: 26},
	}, &probes)

	ep := newBeadsStorePayload(scope, proxiedTarget(), beadsStoreDiagnostic{Store: beads.BeadsStoreNameBdStore}).Endpoint
	if probes != 1 {
		t.Fatalf("probes = %d, want 1 for an unmarked proxy", probes)
	}
	if ep.Probe != "served" || ep.Cursors == nil {
		t.Fatalf("probe = %q cursors = %v, want served with cursors", ep.Probe, ep.Cursors)
	}
	if ep.ControlProto != 0 {
		t.Errorf("control_proto = %d, want 0 for an unmarked record", ep.ControlProto)
	}
}
