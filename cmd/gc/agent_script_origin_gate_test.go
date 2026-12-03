package main

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// The vc-ozanp5 origin-gate refusal, byte-for-byte as poolDemandGatedTailScript
// (internal/config/workquery.go) emits it for a named session's empty poll.
const originGateRefusalSample = "gc: work_query pool tier not probed: origin=named is not ephemeral; routed pool work (if any) was NOT considered"

// TestAgentScriptTreatsOriginGateRefusalAsNoWork pins the interaction between
// two deliberate designs: the origin-gate refusal is AUDIBLE on stderr on
// every named session's empty poll (vc-ozanp5 / ga-bea6p — an empty hook must
// be distinguishable from a drained queue), and script-mode's exit-1
// classifier treats any non-"warning" stderr line as a hard hook failure.
// Together they made EVERY idle named script-mode agent exit 1 with
// "gc hook failed" instead of taking the graceful empty turn. The refusal is a
// policy disclosure, not a failure: it stays on stderr, and only its
// classification changes.
func TestAgentScriptTreatsOriginGateRefusalAsNoWork(t *testing.T) {
	t.Parallel()
	// The refusal reaches script mode only through hookWorkQueryRunner, which
	// stamps every exit-0 stderr line with hookWorkQueryDiagPrefix; that stamp
	// is the classification signal, so the sample is fed in the stamped form.
	if !agentScriptHookExitIsNoWork(1, "", hookWorkQueryDiagPrefix+originGateRefusalSample+"\n") {
		t.Fatal("origin-gate refusal classified as a hook FAILURE; every idle named script-mode agent exits 1 instead of the graceful no-work turn")
	}
	// The classifier must not become a blanket allowlist: a real error line
	// alongside the refusal still fails.
	if agentScriptHookExitIsNoWork(1, "", hookWorkQueryDiagPrefix+originGateRefusalSample+"\ngc hook: running work query: exit status 1\n") {
		t.Fatal("a genuine hook error was swallowed once the gate-refusal line became benign")
	}
}

// TestOriginGateRefusalPrefixMatchesEmitter locks the benign-line prefix in
// cmd_agent_script.go to the actual emitter in internal/config/workquery.go
// (poolDemandGatedTailScript), in the repo's source-lock idiom: if the emitted
// text changes shape, this fails here instead of silently re-breaking every
// idle named script agent.

// TestAgentScriptTreatsGatedExitCodeAsNoWork pins the script-mode reading of
// vc-0sub S1's distinct exit code. The discovery door now exits
// hookExitPoolTierGated when a run is empty because the origin gate refused
// the pool tier; script mode consumes exit codes directly, so the classifier
// must take that code as the graceful empty turn — but ONLY when the refusal
// actually rode the stderr. An exit 3 from anything else is an unknown code
// and keeps the fail-closed reading ("any exit other than 1/3-with-refusal is
// never the empty turn").
func TestAgentScriptTreatsGatedExitCodeAsNoWork(t *testing.T) {
	t.Parallel()
	if !agentScriptHookExitIsNoWork(hookExitPoolTierGated, "", hookWorkQueryDiagPrefix+originGateRefusalSample+"\n") {
		t.Fatal("gated exit code with the refusal line classified as a hook FAILURE; every gated " +
			"manual script-mode seat reports \"gc hook failed\" instead of the graceful empty turn")
	}
	// Fail closed: exit 3 without the refusal is not the gated contract. If a
	// future exit-3 producer appears, it must teach the classifier, not inherit
	// the benign reading.
	if agentScriptHookExitIsNoWork(hookExitPoolTierGated, "", "") {
		t.Fatal("exit 3 without any origin-gate refusal was classified as no-work; " +
			"the gated reading must require the refusal on stderr")
	}
	// The refusal makes exit 3 the empty turn only when the rest of stderr
	// passes the same line checks as exit 1: a gated seat whose own store read
	// also failed, or that printed an unexplained error, is a hook failure.
	refusal := hookWorkQueryDiagPrefix + originGateRefusalSample + "\n"
	if agentScriptHookExitIsNoWork(hookExitPoolTierGated, "", refusal+bdWarningStderrSample) {
		t.Fatal("exit 3 with the refusal AND a store-unavailable line was classified as no-work; " +
			"a gated seat whose store read failed reports a quiet empty turn instead of \"gc hook failed\"")
	}
	if agentScriptHookExitIsNoWork(hookExitPoolTierGated, "", refusal+"gc hook: running work query: exit status 1\n") {
		t.Fatal("exit 3 with the refusal AND an unexpected non-diagnostic line was classified as no-work")
	}
}

// mysqlDriverChatterSample is the shape of benign stderr a federated city's bd
// legs emit on a successful poll: go-sql-driver logging a dropped connection
// before its retry succeeds. The query exits 0 with "[]"; only stderr is noisy.
const mysqlDriverChatterSample = "[mysql] 2026/08/31 10:00:00 packets.go:37: unexpected EOF"

// TestAgentScriptTreatsStderrOfSuccessfulWorkQueryAsBenign pins that stderr
// text from a work query that EXITED 0 is never a failure signal. On a
// federated city the bd legs of the generated query run with stderr attached
// (readyReaderStderrSink is "" when topo.FederatedReady), so driver chatter like
// mysqlDriverChatterSample reaches gc hook's stderr on every idle poll. Script
// mode only sees gc hook's exit code, which is 1 for BOTH no-work and a failed
// read, so the runner has to carry "the query exited 0" into the forwarded
// line itself — otherwise the classifier turned every idle poll on such a city
// into "gc hook failed".
func TestAgentScriptTreatsStderrOfSuccessfulWorkQueryAsBenign(t *testing.T) {
	t.Parallel()
	var hookStderr bytes.Buffer
	run := hookWorkQueryRunner(&hookStderr)
	out, err := run(`printf '%s\n' "`+mysqlDriverChatterSample+`" >&2; printf '[]'`, "", nil)
	if err != nil {
		t.Fatalf("work query exited non-zero: %v", err)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("work query stdout = %q, want []", out)
	}
	// The chatter must still be audible: forwarding is the whole point of the
	// diag path (an empty hook must be distinguishable from a drained queue).
	if !strings.Contains(hookStderr.String(), mysqlDriverChatterSample) {
		t.Fatalf("runner dropped the query's stderr: %q", hookStderr.String())
	}
	if !agentScriptHookExitIsNoWork(1, out, hookStderr.String()) {
		t.Fatalf("stderr from a work query that exited 0 was classified as a hook FAILURE; every idle poll on a federated city exits 1 with \"gc hook failed\":\nstderr=%q", hookStderr.String())
	}

	// Through the script-mode entrypoint: a hook that polled empty (exit 1)
	// after forwarding that chatter takes the graceful no-work turn.
	var scriptStderr bytes.Buffer
	bead, ok, err := agentScriptHookBeadWithRunner(&scriptStderr, func(_ []string, _ bool, _ string, stdout, stderr io.Writer) int {
		_, _ = stderr.Write(hookStderr.Bytes())
		_, _ = io.WriteString(stdout, out)
		return 1
	})
	if err != nil {
		t.Fatalf("agentScriptHookBeadWithRunner: %v (stderr=%q)", err, scriptStderr.String())
	}
	if ok || bead.ID != "" {
		t.Fatalf("empty poll returned a bead: %+v", bead)
	}
	if !strings.Contains(scriptStderr.String(), mysqlDriverChatterSample) {
		t.Fatalf("script mode dropped the forwarded chatter: %q", scriptStderr.String())
	}
}

// The failure path is untouched: a work query that exits non-zero is still a
// hook error, with its stderr folded into the error line, whatever it said.
// (An application error, not a transport marker: a transport-class message on
// a FAILED query is the store-unavailable exit-2 path, pinned elsewhere.)
func TestAgentScriptStillFailsWhenWorkQueryExitsNonZero(t *testing.T) {
	t.Parallel()
	var hookStderr bytes.Buffer
	run := hookWorkQueryRunner(&hookStderr)
	_, err := run(`printf 'Error: unknown flag: --nope\n' >&2; exit 1`, "", nil)
	if err == nil {
		t.Fatal("work query exit 1 returned nil error")
	}
	if hookStderr.Len() != 0 {
		t.Fatalf("a failed query's stderr must ride the error, not the diag stream: %q", hookStderr.String())
	}
	// doHook renders that error the way gc hook does: every work-query
	// failure exits 2 (reportWorkQueryFailure), never the empty-queue exit 1,
	// and the classifier must still call it a failure.
	var stdout, stderr bytes.Buffer
	code := doHook("q", "", false, func(string, string) (string, error) { return "", err }, &stdout, &stderr, hookVisibility{})
	if code != 2 {
		t.Fatalf("doHook = %d, want 2", code)
	}
	if agentScriptHookExitIsNoWork(code, stdout.String(), stderr.String()) {
		t.Fatalf("a failed work query was classified as no-work:\nstderr=%q", stderr.String())
	}
}
