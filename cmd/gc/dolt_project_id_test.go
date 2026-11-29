package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gcapi "github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/beads/proxyendpoint"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/test/dolttest"
)

// projectIdentityRecordingRecorder captures emitted events for assertions.
//
// MERGE INTENT (v1.4.0 resync): fork-only helper (absent upstream). The merge
// kept its four call sites but dropped the definition, so the package no longer
// compiled. Restored verbatim from fork/main.
type projectIdentityRecordingRecorder struct {
	records []events.Event
}

func (r *projectIdentityRecordingRecorder) Record(e events.Event) {
	r.records = append(r.records, e)
}

func TestEnsureProjectIDCmdRequiresCityFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cmd := newEnsureProjectIDCmd(&stdout, &stderr)
	metadataPath := filepath.Join(t.TempDir(), ".beads", "metadata.json")
	cmd.SetArgs([]string{
		"--metadata", metadataPath,
		"--port", "3306",
		"--database", "hq",
	})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("ensure-project-id without --city succeeded")
	}
	if !strings.Contains(err.Error(), `required flag(s) "city" not set`) {
		t.Fatalf("ensure-project-id error = %v, want required --city", err)
	}
}

// An explicitly empty --port is a managed caller's bug, not a request to
// resolve the endpoint from the provider-owned binding; it must fail loudly.
func TestEnsureProjectIDCmdEmptyPortFailsLoud(t *testing.T) {
	scope := t.TempDir()
	metadataPath := writeProjectIDMetadataFile(t, scope, "")
	var stdout, stderr bytes.Buffer
	cmd := newEnsureProjectIDCmd(&stdout, &stderr)
	cmd.SetArgs([]string{
		"--city", scope,
		"--metadata", metadataPath,
		"--port", "",
		"--database", "hq",
	})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true

	if err := cmd.Execute(); err == nil {
		t.Fatalf("ensure-project-id with empty --port succeeded; stdout=%q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "missing port") {
		t.Fatalf("ensure-project-id stderr = %q, want missing port", stderr.String())
	}
}

func TestResolveProviderOwnedProjectIdentityTarget(t *testing.T) {
	clearProxyEnvironment := func(t *testing.T) {
		t.Helper()
		for _, name := range []string{
			proxyendpoint.RootPathEnv,
			proxyendpoint.DoltDataDirEnv,
			proxyendpoint.SharedServerModeEnv,
			proxyendpoint.SharedServerDirEnv,
		} {
			t.Setenv(name, "")
		}
	}
	writeMetadata := func(t *testing.T, scope string, extra map[string]any) string {
		t.Helper()
		metadataPath := writeProjectIDMetadataFile(t, scope, "")
		data, err := os.ReadFile(metadataPath)
		if err != nil {
			t.Fatal(err)
		}
		var metadata map[string]any
		if err := json.Unmarshal(data, &metadata); err != nil {
			t.Fatal(err)
		}
		for key, value := range extra {
			metadata[key] = value
		}
		data, err = json.Marshal(metadata)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(metadataPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return metadataPath
	}
	writeConfig := func(t *testing.T, scope, config string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(scope, ".beads", "config.yaml"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSidecar := func(t *testing.T, scope, rootPath string) {
		t.Helper()
		data, err := json.Marshal(proxyendpoint.Sidecar{RootPath: rootPath})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(proxyendpoint.SidecarPath(filepath.Join(scope, ".beads")), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	makeProxyRecord := func(t *testing.T, root string, pid, port int) proxyendpoint.Record {
		t.Helper()
		rootID, err := proxyendpoint.RootID(root)
		if err != nil {
			t.Fatalf("identify proxy root: %v", err)
		}
		return proxyendpoint.Record{
			PID:         pid,
			Port:        port,
			UpstreamID:  "step30-test-upstream",
			Schema:      proxyendpoint.SchemaV2,
			Kind:        proxyendpoint.RecordKind,
			Birth:       proxyendpoint.BirthToken("test-boot", fmt.Sprint(pid)),
			RootID:      rootID,
			ControlPort: port + 1,
		}
	}
	writeProxyRecord := func(t *testing.T, root string, record proxyendpoint.Record) {
		t.Helper()
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(proxyendpoint.PIDPath(root), data, 0o600); err != nil {
			t.Fatalf("write proxy endpoint record: %v", err)
		}
	}
	processTable := func(record proxyendpoint.Record, alive bool, argv []string, birth string) proxyendpoint.ProcessTable {
		return proxyendpoint.ProcessTable{
			Alive: func(pid int) bool { return alive && pid == record.PID },
			Argv:  func(int) ([]string, error) { return argv, nil },
			Birth: func(int) (string, error) { return birth, nil },
		}
	}
	proxyArgv := func(root string) []string {
		return []string{"bd", proxyendpoint.ChildVerb, proxyendpoint.RootFlag, root, proxyendpoint.IdleTimeoutFlag, "0"}
	}
	proxiedScope := func(t *testing.T, rootPath string) (string, string) {
		t.Helper()
		scope := t.TempDir()
		metadataPath := writeMetadata(t, scope, map[string]any{"dolt_mode": "proxied-server"})
		writeConfig(t, scope, "issue_prefix: gc\n")
		writeSidecar(t, scope, rootPath)
		return scope, metadataPath
	}

	t.Run("direct local reads bd server port", func(t *testing.T) {
		clearProxyEnvironment(t)
		scope := t.TempDir()
		metadataPath := writeMetadata(t, scope, nil)
		writeConfig(t, scope, "issue_prefix: gc\n")
		listener := listenOnRandomPort(t)
		t.Cleanup(func() {
			if err := listener.Close(); err != nil {
				t.Errorf("close bd server fixture listener: %v", err)
			}
		})
		port := fmt.Sprintf("%d", listener.Addr().(*net.TCPAddr).Port)
		beadsDir := filepath.Join(scope, ".beads")
		if err := os.WriteFile(filepath.Join(beadsDir, "dolt-server.pid"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, "dolt-server.port"), []byte(port+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		target, err := resolveProviderOwnedProjectIdentityTargetWithProcessTable(metadataPath, scope, "hq", "provider-user", proxyendpoint.ProcessTable{})
		if err != nil {
			t.Fatalf("resolve provider-owned target: %v", err)
		}
		if target.Host != "127.0.0.1" || target.Port != port || target.Database != "hq" || target.User != "provider-user" {
			t.Fatalf("target = %+v, want local bd endpoint 127.0.0.1:%s/hq as provider-user", target, port)
		}
	})

	t.Run("direct external socket reads bd binding", func(t *testing.T) {
		clearProxyEnvironment(t)
		scope := t.TempDir()
		metadataPath := writeMetadata(t, scope, map[string]any{
			"dolt_server_socket": "/run/dolt/provider.sock",
		})
		writeConfig(t, scope, "issue_prefix: gc\n")
		target, err := resolveProviderOwnedProjectIdentityTargetWithProcessTable(metadataPath, scope, "hosted", "", proxyendpoint.ProcessTable{})
		if err != nil {
			t.Fatalf("resolve provider-owned target: %v", err)
		}
		if target.Socket != "/run/dolt/provider.sock" || target.Database != "hosted" {
			t.Fatalf("target = %+v, want socket endpoint and hosted database", target)
		}
	})

	t.Run("proxied local reads live proxy port", func(t *testing.T) {
		clearProxyEnvironment(t)
		scope, metadataPath := proxiedScope(t, "relocated/proxy-root")
		beadsDir := filepath.Join(scope, ".beads")
		root := filepath.Join(beadsDir, "relocated", "proxy-root")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		record := makeProxyRecord(t, root, 4242, 45123)
		writeProxyRecord(t, root, record)
		target, err := resolveProviderOwnedProjectIdentityTargetWithProcessTable(
			metadataPath, scope, "hq", "", processTable(record, true, proxyArgv(root), record.Birth),
		)
		if err != nil {
			t.Fatalf("resolve provider-owned target: %v", err)
		}
		if target.Host != proxyendpoint.Host || target.Port != "45123" || target.Database != "hq" {
			t.Fatalf("target = %+v, want canonical endpoint %s:45123/hq", target, proxyendpoint.Host)
		}
	})

	t.Run("proxied local identity session dials the data port through BDPROXY1", func(t *testing.T) {
		clearProxyEnvironment(t)
		scope, metadataPath := proxiedScope(t, "proxy-root")
		root := filepath.Join(scope, ".beads", "proxy-root")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		// The shape bd writes when its proxy starts: 64 hex characters.
		secret := strings.Repeat("6a1f0c3e", 8)
		if err := os.WriteFile(filepath.Join(root, "proxy.secret"), []byte(secret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		listener := listenOnRandomPort(t)
		t.Cleanup(func() { _ = listener.Close() })
		port := listener.Addr().(*net.TCPAddr).Port
		record := makeProxyRecord(t, root, 4247, port)
		writeProxyRecord(t, root, record)
		target, err := resolveProviderOwnedProjectIdentityTargetWithProcessTable(
			metadataPath, scope, "hq", "", processTable(record, true, proxyArgv(root), record.Birth),
		)
		if err != nil {
			t.Fatalf("resolve provider-owned target: %v", err)
		}
		if !strings.EqualFold(target.DoltMode, "proxied-server") {
			t.Fatalf("target.DoltMode = %q, want proxied-server so the identity session dials through the proxy root", target.DoltMode)
		}
		// A bd proxy reads the client's hello before any MySQL byte. The
		// fixture reads the hello's prefix and hangs up, as bd does on a hello
		// it cannot verify; a plain MySQL client sends nothing and waits for a
		// greeting instead.
		const helloPrefix = "BDPROXY1 "
		firstBytes := make(chan string, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				firstBytes <- ""
				return
			}
			defer conn.Close() //nolint:errcheck
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, len(helloPrefix))
			n, _ := io.ReadFull(conn, buf)
			firstBytes <- string(buf[:n])
		}()
		if _, err := ensureManagedDoltProjectIDAtTarget(metadataPath, target, scope, events.Discard); err == nil {
			t.Fatal("ensureManagedDoltProjectIDAtTarget succeeded against a proxy that refused the hello")
		}
		select {
		case got := <-firstBytes:
			if got != helloPrefix {
				t.Fatalf("proxy data port first bytes = %q, want the BDPROXY1 hello %q", got, helloPrefix)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the identity session never dialed the proxy data port")
		}
	})

	t.Run("proxied external identity session dials the upstream without the proxy hello", func(t *testing.T) {
		clearProxyEnvironment(t)
		scope, metadataPath := proxiedScope(t, "proxy-root")
		// An externally bound proxied scope: bd's provider sidecar carries the
		// external upstream, a plain MySQL server with its own credentials.
		sidecarPath := proxyendpoint.SidecarPath(filepath.Join(scope, ".beads"))
		raw, err := os.ReadFile(sidecarPath)
		if err != nil {
			t.Fatal(err)
		}
		var sidecar map[string]any
		if err := json.Unmarshal(raw, &sidecar); err != nil {
			t.Fatal(err)
		}
		sidecar["external"] = map[string]any{"host": "db.example.internal", "port": 3307, "user": "ext-user"}
		data, err := json.Marshal(sidecar)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sidecarPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		target, err := resolveProviderOwnedProjectIdentityTargetWithProcessTable(metadataPath, scope, "hq", "", proxyendpoint.ProcessTable{})
		if err != nil {
			t.Fatalf("resolve provider-owned target: %v", err)
		}
		if !target.External || target.Host != "db.example.internal" || target.Port != "3307" {
			t.Fatalf("target = %+v, want the external upstream db.example.internal:3307", target)
		}
		if !strings.EqualFold(target.DoltMode, "proxied-server") {
			t.Fatalf("target.DoltMode = %q, want proxied-server (the case the proxy dial must not catch)", target.DoltMode)
		}
		if identitySessionDialsThroughProxy(target) {
			t.Fatal("an externally bound proxied scope would be sent the BDPROXY1 hello; its upstream is plain MySQL")
		}
	})

	t.Run("identity session proxy dial covers only a local proxied TCP binding", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			target contract.DoltConnectionTarget
			want   bool
		}{
			{"local proxied", contract.DoltConnectionTarget{DoltMode: "proxied-server", Host: "127.0.0.1", Port: "45123"}, true},
			{"external proxied", contract.DoltConnectionTarget{DoltMode: "proxied-server", Host: "db.example.internal", Port: "3307", External: true}, false},
			{"proxied socket", contract.DoltConnectionTarget{DoltMode: "proxied-server", Socket: "/run/dolt/x.sock"}, false},
			{"direct", contract.DoltConnectionTarget{Host: "127.0.0.1", Port: "3306"}, false},
		} {
			if got := identitySessionDialsThroughProxy(tc.target); got != tc.want {
				t.Errorf("%s: identitySessionDialsThroughProxy = %t, want %t", tc.name, got, tc.want)
			}
		}
	})

	t.Run("proxied local follows ProviderRoot environment precedence", func(t *testing.T) {
		clearProxyEnvironment(t)
		scope, metadataPath := proxiedScope(t, "persisted/proxy-root")
		beadsDir := filepath.Join(scope, ".beads")
		persistedRoot := filepath.Join(beadsDir, "persisted", "proxy-root")
		envRoot := filepath.Join(t.TempDir(), "operator-proxy-root")
		for _, root := range []string{persistedRoot, envRoot} {
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		persistedRecord := makeProxyRecord(t, persistedRoot, 4243, 45124)
		writeProxyRecord(t, persistedRoot, persistedRecord)
		envRecord := makeProxyRecord(t, envRoot, 4244, 45125)
		writeProxyRecord(t, envRoot, envRecord)
		t.Setenv(proxyendpoint.RootPathEnv, envRoot)
		target, err := resolveProviderOwnedProjectIdentityTargetWithProcessTable(
			metadataPath, scope, "hq", "", processTable(envRecord, true, proxyArgv(envRoot), envRecord.Birth),
		)
		if err != nil {
			t.Fatalf("resolve provider-owned target: %v", err)
		}
		if target.Host != proxyendpoint.Host || target.Port != "45125" {
			t.Fatalf("target = %+v, want environment-selected endpoint %s:45125", target, proxyendpoint.Host)
		}
	})

	t.Run("proxied local refuses a copied wrong-root record", func(t *testing.T) {
		clearProxyEnvironment(t)
		scope, metadataPath := proxiedScope(t, "proxy-root")
		root := filepath.Join(scope, ".beads", "proxy-root")
		foreignRoot := filepath.Join(t.TempDir(), "original-proxy-root")
		for _, path := range []string{root, foreignRoot} {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		record := makeProxyRecord(t, foreignRoot, 4245, 45126)
		writeProxyRecord(t, root, record)
		aliveCalled := false
		table := proxyendpoint.ProcessTable{
			Alive: func(int) bool { aliveCalled = true; return true },
			Argv:  func(int) ([]string, error) { return proxyArgv(root), nil },
			Birth: func(int) (string, error) { return record.Birth, nil },
		}
		if _, err := resolveProviderOwnedProjectIdentityTargetWithProcessTable(metadataPath, scope, "hq", "", table); err == nil || !strings.Contains(err.Error(), "not_ours") {
			t.Fatalf("resolve copied proxy record error = %v, want canonical not_ours refusal", err)
		}
		if aliveCalled {
			t.Fatal("process liveness was checked for a copied wrong-root record")
		}
	})

	for _, tc := range []struct {
		name     string
		alive    bool
		argv     func(root string) []string
		birth    func(record proxyendpoint.Record) string
		wantText string
	}{
		{
			name:     "dead generation",
			alive:    false,
			argv:     proxyArgv,
			birth:    func(record proxyendpoint.Record) string { return record.Birth },
			wantText: "dead",
		},
		{
			name:     "foreign process",
			alive:    true,
			argv:     func(string) []string { return []string{"unrelated-process"} },
			birth:    func(record proxyendpoint.Record) string { return record.Birth },
			wantText: "foreign_process",
		},
		{
			name:     "restarted generation",
			alive:    true,
			argv:     proxyArgv,
			birth:    func(proxyendpoint.Record) string { return "different-generation" },
			wantText: "birth_mismatch",
		},
	} {
		t.Run("proxied local refuses "+tc.name, func(t *testing.T) {
			clearProxyEnvironment(t)
			scope, metadataPath := proxiedScope(t, "proxy-root")
			root := filepath.Join(scope, ".beads", "proxy-root")
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			record := makeProxyRecord(t, root, 4246, 45127)
			writeProxyRecord(t, root, record)
			table := processTable(record, tc.alive, tc.argv(root), tc.birth(record))
			if _, err := resolveProviderOwnedProjectIdentityTargetWithProcessTable(metadataPath, scope, "hq", "", table); err == nil || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("resolve non-live proxy error = %v, want canonical %s refusal", err, tc.wantText)
			}
		})
	}
}

func writeProjectIDMetadataFile(t *testing.T, scopeRoot string, projectID string) string {
	t.Helper()
	beadsDir := filepath.Join(scopeRoot, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{
		"backend":       "dolt",
		"database":      "dolt",
		"dolt_database": "hq",
		"dolt_mode":     "server",
	}
	if projectID != "" {
		meta["project_id"] = projectID
	}
	encoded, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	encoded = append(encoded, '\n')
	metadataPath := filepath.Join(beadsDir, "metadata.json")
	if err := os.WriteFile(metadataPath, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	return metadataPath
}

func startProjectIDTestServer(t *testing.T, setupQueries ...string) (string, func()) {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "hq")
	_, port, _, cleanup := startPasswordedDoltServer(t, repoDir, setupQueries...)
	return fmt.Sprintf("%d", port), cleanup
}

func seedDatabaseProjectIDQueries(projectID string) []string {
	return []string{
		"CREATE TABLE IF NOT EXISTS metadata (`key` VARCHAR(255) PRIMARY KEY, value LONGTEXT)",
		fmt.Sprintf("INSERT INTO metadata (`key`, value) VALUES ('_project_id', '%s') ON DUPLICATE KEY UPDATE value = VALUES(value)", projectID),
	}
}

// nativeStorageFixtureBootTimeout bounds fixture cold-boot of a passworded
// Dolt server before beads.OpenNativeStorage. Isolated cost is ~4s; 60s
// leaves headroom for shard-parallel host contention (ga-uswva7).
const nativeStorageFixtureBootTimeout = 60 * time.Second

// TestNativeStorageFixtureBootTimeoutSurvivesShardContention guards against
// ga-uswva7: a 15s budget left ~11s margin over the ~4s isolated cold-boot,
// which shard-parallel contention intermittently exceeded.
func TestNativeStorageFixtureBootTimeoutSurvivesShardContention(t *testing.T) {
	const minSafeBootTimeout = 60 * time.Second
	if nativeStorageFixtureBootTimeout < minSafeBootTimeout {
		t.Fatalf("nativeStorageFixtureBootTimeout = %s, want >= %s (see ga-uswva7: isolated cold-boot ~4s, shard-parallel contention intermittently exceeded 15s)",
			nativeStorageFixtureBootTimeout, minSafeBootTimeout)
	}
}

func startPasswordedDoltServer(t *testing.T, repoDir string, setupQueries ...string) (string, int, int, func()) {
	t.Helper()
	return startRealDoltServer(t, repoDir, "secret", setupQueries...)
}

// startRealDoltServer starts a real dolt sql-server in repoDir and exports
// password as GC_DOLT_PASSWORD. A non-empty password is set on root@'%'; an
// empty one leaves dolt's passwordless root in place.
func startRealDoltServer(t *testing.T, repoDir, password string, setupQueries ...string) (string, int, int, func()) {
	t.Helper()
	skipSlowCmdGCTest(t, "requires a real Dolt server; run make test-cmd-gc-process for full coverage")
	configureTestDoltIdentityEnv(t)

	doltPath := os.Getenv("GC_DOLT_REAL_BINARY")
	var err error
	if doltPath == "" {
		doltPath, err = exec.LookPath("dolt")
		if err != nil {
			t.Skip("dolt not installed")
		}
	}
	if repoDir == "" {
		repoDir = t.TempDir()
	}
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", repoDir, err)
	}

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(doltPath, args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("dolt %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}

	run("init")
	for _, query := range setupQueries {
		run("sql", "-q", query)
	}
	if password != "" {
		run("sql", "-q", "CREATE USER 'root'@'%' IDENTIFIED BY '"+password+"'; GRANT ALL ON *.* TO 'root'@'%';")
	}

	srv := dolttest.StartSQLServer(t, dolttest.SQLServerSpec{
		Dolt: doltPath,
		Args: func(port int) []string {
			return []string{"sql-server", "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", port), "--allow-cleartext-passwords", "--loglevel=warning"}
		},
		Dir: repoDir,
	})
	port := srv.Port
	cleanup := func() {
		_ = srv.Process.Kill()
		<-srv.Exited
	}

	t.Setenv("GC_DOLT_PASSWORD", password)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if err := managedDoltQueryProbeDirect("127.0.0.1", fmt.Sprintf("%d", port), "root"); err == nil {
			return repoDir, port, srv.PID, cleanup
		}
		time.Sleep(250 * time.Millisecond)
	}

	cleanup()
	serverLog, _ := os.ReadFile(srv.LogPath)
	t.Fatalf("dolt sql-server on %d did not become query-ready:\n%s", port, serverLog)
	return "", 0, 0, func() {}
}

func TestManagedDoltHealthCheckWithPasswordUsesDirectHelpersAgainstRealServer(t *testing.T) {
	binDir := t.TempDir()
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skip("dolt not installed")
	}
	t.Setenv("GC_DOLT_REAL_BINARY", realDolt)
	fakeDolt := filepath.Join(binDir, "dolt")
	if err := os.WriteFile(fakeDolt, []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, port, _, cleanup := startPasswordedDoltServer(t, "")
	defer cleanup()

	report, err := managedDoltHealthCheck("0.0.0.0", fmt.Sprintf("%d", port), "root")
	if err != nil {
		t.Fatalf("managedDoltHealthCheck() error = %v", err)
	}
	if !report.QueryReady || report.ReadOnly != "false" {
		t.Fatalf("managedDoltHealthCheck() = %+v, want query-ready writable server", report)
	}
	if report.ConnectionCount == "" {
		t.Fatalf("managedDoltHealthCheck() = %+v, want connection count", report)
	}
}

func TestManagedDoltWaitReadyWithPasswordUsesDirectQueryProbe(t *testing.T) {
	binDir := t.TempDir()
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skip("dolt not installed")
	}
	t.Setenv("GC_DOLT_REAL_BINARY", realDolt)
	fakeDolt := filepath.Join(binDir, "dolt")
	if err := os.WriteFile(fakeDolt, []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	repoDir, port, pid, cleanup := startPasswordedDoltServer(t, "")
	defer cleanup()

	report, err := waitForManagedDoltReady(repoDir, "0.0.0.0", fmt.Sprintf("%d", port), "root", pid, 5*time.Second, false)
	if err != nil {
		t.Fatalf("waitForManagedDoltReady() error = %v", err)
	}
	if !report.Ready || !report.PIDAlive {
		t.Fatalf("waitForManagedDoltReady() = %+v, want ready pid_alive", report)
	}
}

func TestRecoverManagedDoltProcessWithPasswordReusesHealthyRealServer(t *testing.T) {
	skipSlowCmdGCTest(t, "requires a managed dolt server; run make test-cmd-gc-process for full coverage")
	cityPath := t.TempDir()
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		t.Fatalf("resolveManagedDoltRuntimeLayout: %v", err)
	}
	if err := os.MkdirAll(layout.DataDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(data dir): %v", err)
	}

	_, port, pid, cleanup := startPasswordedDoltServer(t, layout.DataDir, "CREATE DATABASE IF NOT EXISTS `hq`")
	defer cleanup()
	t.Cleanup(func() {
		if state, err := readDoltRuntimeStateFile(layout.StateFile); err == nil && state.PID > 0 {
			_ = terminateManagedDoltPID("", state.PID)
		}
	})

	if err := os.MkdirAll(filepath.Dir(layout.PIDFile), 0o755); err != nil {
		t.Fatalf("MkdirAll(runtime dir): %v", err)
	}
	if err := os.WriteFile(layout.PIDFile, []byte(fmt.Sprintf("%d\n", pid)), 0o644); err != nil {
		t.Fatalf("WriteFile(pid): %v", err)
	}
	if err := writeDoltRuntimeStateFile(layout.StateFile, doltRuntimeState{
		Running:   true,
		PID:       pid,
		Port:      port,
		DataDir:   layout.DataDir,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("writeDoltRuntimeStateFile: %v", err)
	}

	report, err := recoverManagedDoltProcess(cityPath, "127.0.0.1", fmt.Sprintf("%d", port), "root", "warning", 10*time.Second)
	if err != nil {
		t.Fatalf("recoverManagedDoltProcess() error = %v", err)
	}
	if !report.Ready || !report.Healthy {
		t.Fatalf("recoverManagedDoltProcess() = %+v, want ready healthy", report)
	}
	if !report.HadPID {
		t.Fatalf("recoverManagedDoltProcess() HadPID = false, want true")
	}
	if report.PID != pid {
		t.Fatalf("recoverManagedDoltProcess() pid = %d, want reused pid %d", report.PID, pid)
	}
	if report.Port != port {
		t.Fatalf("recoverManagedDoltProcess() port = %d, want %d", report.Port, port)
	}
	if report.Restarted {
		t.Fatalf("recoverManagedDoltProcess() Restarted = true, want false")
	}
}

func TestProjectIdentityL3AdapterContractAndManagedComposition(t *testing.T) {
	skipSlowCmdGCTest(t, "requires a managed dolt server; run make test-cmd-gc-process for full coverage")
	cityDir := t.TempDir()
	repoDir := filepath.Join(cityDir, "hq")
	_, port, _, cleanup := startPasswordedDoltServer(t, repoDir)
	defer cleanup()
	portString := fmt.Sprintf("%d", port)

	db, err := managedDoltOpenDatabase("127.0.0.1", portString, "root", "hq")
	if err != nil {
		t.Fatalf("managedDoltOpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("PingContext with password: %v", err)
	}

	runProjectIdentityL3SeedContract(
		t,
		func(ctx context.Context) (string, bool, error) {
			return readDatabaseProjectID(ctx, db)
		},
		func(ctx context.Context, projectID string) (bool, error) {
			return seedDatabaseProjectID(ctx, db, projectID)
		},
	)

	if _, err := db.ExecContext(ctx, "DELETE FROM metadata WHERE `key` = '_project_id'"); err != nil {
		t.Fatalf("delete database _project_id: %v", err)
	}
	if projectID, ok, err := readDatabaseProjectID(ctx, db); err != nil || ok || projectID != "" {
		t.Fatalf("L3 after contract reset = (%q, %v, %v), want absent", projectID, ok, err)
	}

	scopeRoot := filepath.Join(cityDir, "rigs", "demo")
	metadataPath := writeProjectIDMetadataFile(t, scopeRoot, "composition-id")
	if err := contract.WriteProjectIdentity(fsys.OSFS{}, scopeRoot, "composition-id"); err != nil {
		t.Fatalf("WriteProjectIdentity: %v", err)
	}
	recorder := &projectIdentityApplyRecordingRecorder{}
	report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", portString, "root", "hq", cityDir, recorder)
	if err != nil {
		t.Fatalf("ensureManagedDoltProjectIDWithRecorder: %v", err)
	}
	wantReport := managedDoltProjectIDReport{
		ProjectID:       "composition-id",
		DatabaseUpdated: true,
		Source:          "l3-seed",
		Layer:           "l1",
	}
	if report != wantReport {
		t.Fatalf("report = %+v, want %+v", report, wantReport)
	}
	assertProjectIdentityApplyStampedEvents(t, recorder.records, []projectIdentityApplyStampedEvent{
		{source: "cache_repair", layer: "L3", newID: "composition-id"},
	})
	l1, l1OK, err := contract.ReadProjectIdentity(fsys.OSFS{}, scopeRoot)
	if err != nil {
		t.Fatalf("ReadProjectIdentity: %v", err)
	}
	l2, err := readManagedMetadataProjectID(metadataPath)
	if err != nil {
		t.Fatalf("readManagedMetadataProjectID: %v", err)
	}
	l3, l3OK, err := readDatabaseProjectID(ctx, db)
	if err != nil {
		t.Fatalf("readDatabaseProjectID: %v", err)
	}
	if !l1OK || !l3OK || l1 != "composition-id" || l2 != "composition-id" || l3 != "composition-id" {
		t.Fatalf("composition state = (L1:%q/%v L2:%q L3:%q/%v), want composition-id in all layers", l1, l1OK, l2, l3, l3OK)
	}
}

// TestEnsureProjectIDRestoresFromCityIdentityMap covers the L0 pre-heal path
// added by vp-cz7o.21. Requires a managed Dolt server.
func TestEnsureProjectIDRestoresFromCityIdentityMap(t *testing.T) {
	skipSlowCmdGCTest(t, "requires a managed dolt server; run make test-cmd-gc-process for full coverage")

	const canonicalID = "c3c9af4a-0000-0000-0000-000000000000"
	const differentID = "different-uuid-9999-0000-000000000000"

	writeCityTOMLForRig := func(t *testing.T, cityDir, rigName, rigPath, projectID string) {
		t.Helper()
		content := "[[rigs]]\nname = \"" + rigName + "\"\npath = \"" + rigPath + "\"\n\n" +
			"[identity_map]\n" + rigName + " = { project_id = \"" + projectID + "\" }\n"
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("case1_L1_absent_L3_matches_L0_repairs_L1_L2", func(t *testing.T) {
		// L1 absent, L3==L0 → pre-heal writes L1 and L2; reconcile returns NoOp,
		// but the report must still say both files were rewritten from L0.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, "")
		port, cleanup := startProjectIDTestServer(t, seedDatabaseProjectIDQueries(canonicalID)...)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err != nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder: %v", err)
		}
		wantReport := managedDoltProjectIDReport{
			ProjectID:           canonicalID,
			IdentityFileUpdated: true,
			MetadataUpdated:     true,
			Source:              "restored_from_canonical",
			Layer:               "l0",
		}
		if report != wantReport {
			t.Fatalf("report = %+v, want %+v", report, wantReport)
		}
		assertProjectIdentityFile(t, scopeRoot, canonicalID)
		assertMetadataProjectID(t, metadataPath, canonicalID)
		assertDatabaseProjectID(t, port, canonicalID)

		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 1 {
			t.Fatalf("emitted %d event(s), want exactly one restored_from_canonical: %+v", len(payloads), payloads)
		}
		if p := payloads[0]; p.Source != "restored_from_canonical" || p.Layer != "L0" || p.OldID != "" || p.NewID != canonicalID {
			t.Fatalf("event = %+v, want restored_from_canonical L0 -> %s", p, canonicalID)
		}
	})

	t.Run("case1b_L1_regenerated_wrong_L3_matches_L0_repairs_L1_L2", func(t *testing.T) {
		// L1 and L2 were regenerated to a wrong value, L3==L0 → pre-heal
		// overwrites both from L0 and the report reflects the rewrite.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, differentID)
		if err := contract.WriteProjectIdentity(fsys.OSFS{}, scopeRoot, differentID); err != nil {
			t.Fatalf("WriteProjectIdentity: %v", err)
		}
		port, cleanup := startProjectIDTestServer(t, seedDatabaseProjectIDQueries(canonicalID)...)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err != nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder: %v", err)
		}
		wantReport := managedDoltProjectIDReport{
			ProjectID:           canonicalID,
			IdentityFileUpdated: true,
			MetadataUpdated:     true,
			Source:              "restored_from_canonical",
			Layer:               "l0",
		}
		if report != wantReport {
			t.Fatalf("report = %+v, want %+v", report, wantReport)
		}
		assertProjectIdentityFile(t, scopeRoot, canonicalID)
		assertMetadataProjectID(t, metadataPath, canonicalID)

		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 1 {
			t.Fatalf("emitted %d event(s), want exactly one restored_from_canonical: %+v", len(payloads), payloads)
		}
		if p := payloads[0]; p.Source != "restored_from_canonical" || p.Layer != "L0" || p.OldID != differentID || p.NewID != canonicalID {
			t.Fatalf("event = %+v, want restored_from_canonical L0 %s -> %s", p, differentID, canonicalID)
		}
	})

	t.Run("case2_L3_disagrees_with_L0_refuses_and_writes_nothing", func(t *testing.T) {
		// L3≠L0 with L1/L2 absent is the 2026-06-20 wipe shape. The pre-heal
		// must emit canonical_l3_mismatch and refuse, so reconcile never gets
		// the chance to adopt the non-canonical L3 id into L1/L2.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, "")
		port, cleanup := startProjectIDTestServer(t, seedDatabaseProjectIDQueries(differentID)...)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err == nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder succeeded with report %+v, want canonical mismatch refusal", report)
		}
		for _, want := range []string{"canonical identity mismatch", scopeRoot, canonicalID, differentID, "human triage"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want it to mention %q", err, want)
			}
		}
		if report != (managedDoltProjectIDReport{}) {
			t.Fatalf("report = %+v, want zero report on refusal", report)
		}
		assertProjectIdentityFileAbsent(t, scopeRoot)
		assertMetadataProjectID(t, metadataPath, "")
		assertDatabaseProjectID(t, port, differentID)

		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 1 {
			t.Fatalf("emitted %d event(s), want exactly one canonical_l3_mismatch: %+v", len(payloads), payloads)
		}
		if p := payloads[0]; p.Source != "canonical_l3_mismatch" || p.Layer != "L0" || p.OldID != canonicalID || p.NewID != differentID {
			t.Fatalf("event = %+v, want canonical_l3_mismatch L0 %s vs %s", p, canonicalID, differentID)
		}
	})

	t.Run("case3_L1_already_matches_L0_noop", func(t *testing.T) {
		// L1==L0==L3 → pre-heal condition false; reconcile returns NoOp.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, canonicalID)
		if err := contract.WriteProjectIdentity(fsys.OSFS{}, scopeRoot, canonicalID); err != nil {
			t.Fatalf("WriteProjectIdentity: %v", err)
		}
		port, cleanup := startProjectIDTestServer(t, seedDatabaseProjectIDQueries(canonicalID)...)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err != nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder: %v", err)
		}
		if report.ProjectID != canonicalID || report.Source != "match" {
			t.Fatalf("report = %+v, want match/noop", report)
		}
		if report.IdentityFileUpdated || report.MetadataUpdated || report.DatabaseUpdated {
			t.Fatalf("unexpected update on noop path: %+v", report)
		}
		if len(rec.records) != 0 {
			t.Fatalf("emitted %d event(s) on noop path, want none: %+v", len(rec.records), rec.records)
		}
	})

	t.Run("case4_no_identity_map_entry_preheal_skipped", func(t *testing.T) {
		// city.toml has no [identity_map] → pre-heal skips entirely.
		// Existing reconcile adopts from L3 (L1 absent, L2 absent, L3 present).
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"),
			[]byte("[workspace]\nname = \"demo\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, "")
		port, cleanup := startProjectIDTestServer(t, seedDatabaseProjectIDQueries(canonicalID)...)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err != nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder: %v", err)
		}
		if report.ProjectID != canonicalID {
			t.Fatalf("report.ProjectID = %q, want %q (L3)", report.ProjectID, canonicalID)
		}
		for _, p := range decodeProjectIdentityStampedPayloads(t, rec.records) {
			if p.Source == "restored_from_canonical" {
				t.Fatal("restored_from_canonical emitted when no identity_map entry")
			}
		}
	})

	t.Run("case5_L3_absent_L1_absent_restores_from_L0_and_seeds_L3", func(t *testing.T) {
		// Re-init-to-empty shape: identity_map has the canonical id, the DB has
		// no project_id row, L1 is missing, L2 has none. The canonical id must
		// be restored into L1/L2 and seeded into L3 — never a freshly minted one.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, "")
		port, cleanup := startProjectIDTestServer(t)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err != nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder: %v", err)
		}
		wantReport := managedDoltProjectIDReport{
			ProjectID:           canonicalID,
			IdentityFileUpdated: true,
			MetadataUpdated:     true,
			DatabaseUpdated:     true,
			Source:              "restored_from_canonical",
			Layer:               "l0",
		}
		if report != wantReport {
			t.Fatalf("report = %+v, want %+v", report, wantReport)
		}
		assertProjectIdentityFile(t, scopeRoot, canonicalID)
		assertMetadataProjectID(t, metadataPath, canonicalID)
		assertDatabaseProjectID(t, port, canonicalID)

		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 2 {
			t.Fatalf("emitted %d event(s), want restored_from_canonical then cache_repair L3: %+v", len(payloads), payloads)
		}
		if p := payloads[0]; p.Source != "restored_from_canonical" || p.Layer != "L0" || p.OldID != "" || p.NewID != canonicalID {
			t.Fatalf("event[0] = %+v, want restored_from_canonical L0 -> %s", p, canonicalID)
		}
		if p := payloads[1]; p.Source != "cache_repair" || p.Layer != "L3" || p.NewID != canonicalID {
			t.Fatalf("event[1] = %+v, want cache_repair L3 -> %s", p, canonicalID)
		}
	})

	t.Run("case5b_L3_absent_L1_absent_L2_matches_L0_restores_L1_only", func(t *testing.T) {
		// Same shape but metadata.json already carries the canonical id: L1 is
		// restored, L2 is left alone, and L3 is seeded.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, canonicalID)
		port, cleanup := startProjectIDTestServer(t)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err != nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder: %v", err)
		}
		wantReport := managedDoltProjectIDReport{
			ProjectID:           canonicalID,
			IdentityFileUpdated: true,
			DatabaseUpdated:     true,
			Source:              "restored_from_canonical",
			Layer:               "l0",
		}
		if report != wantReport {
			t.Fatalf("report = %+v, want %+v", report, wantReport)
		}
		assertProjectIdentityFile(t, scopeRoot, canonicalID)
		assertDatabaseProjectID(t, port, canonicalID)
	})

	t.Run("case5c_L3_absent_L1_absent_L2_disagrees_with_L0_refuses", func(t *testing.T) {
		// With no L3 to break the tie, an L2 that disagrees with L0 is not
		// guessed at: refuse and write nothing.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, differentID)
		port, cleanup := startProjectIDTestServer(t)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err == nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder succeeded with report %+v, want canonical mismatch refusal", report)
		}
		for _, want := range []string{"canonical identity mismatch", scopeRoot, canonicalID, differentID, "human triage"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want it to mention %q", err, want)
			}
		}
		assertProjectIdentityFileAbsent(t, scopeRoot)
		assertMetadataProjectID(t, metadataPath, differentID)
		assertDatabaseProjectIDAbsent(t, port)

		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 1 {
			t.Fatalf("emitted %d event(s), want exactly one canonical_l2_mismatch: %+v", len(payloads), payloads)
		}
		if p := payloads[0]; p.Source != "canonical_l2_mismatch" || p.Layer != "L0" || p.OldID != canonicalID || p.NewID != differentID {
			t.Fatalf("event = %+v, want canonical_l2_mismatch L0 %s vs %s", p, canonicalID, differentID)
		}
	})

	t.Run("case5d_L3_absent_L1_disagrees_with_L0_refuses", func(t *testing.T) {
		// L1 was regenerated to a wrong value and the DB is empty: with no L3
		// to break the tie, refuse rather than seed L3 from the wrong L1.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, "")
		if err := contract.WriteProjectIdentity(fsys.OSFS{}, scopeRoot, differentID); err != nil {
			t.Fatalf("WriteProjectIdentity: %v", err)
		}
		port, cleanup := startProjectIDTestServer(t)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err == nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder succeeded with report %+v, want canonical mismatch refusal", report)
		}
		for _, want := range []string{"canonical identity mismatch", scopeRoot, canonicalID, "identity file says " + differentID, "human triage"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want it to mention %q", err, want)
			}
		}
		if report != (managedDoltProjectIDReport{}) {
			t.Fatalf("report = %+v, want zero report on refusal", report)
		}
		assertProjectIdentityFile(t, scopeRoot, differentID)
		assertMetadataProjectID(t, metadataPath, "")
		assertDatabaseProjectIDAbsent(t, port)

		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 1 {
			t.Fatalf("emitted %d event(s), want exactly one canonical_l1_mismatch: %+v", len(payloads), payloads)
		}
		if p := payloads[0]; p.Source != "canonical_l1_mismatch" || p.Layer != "L0" || p.OldID != canonicalID || p.NewID != differentID {
			t.Fatalf("event = %+v, want canonical_l1_mismatch L0 %s vs %s", p, canonicalID, differentID)
		}
	})

	t.Run("case7_fully_propagated_canonical_mismatch_refuses_and_names_the_remedy", func(t *testing.T) {
		// L1 == L2 == L3, all disagreeing with the canonical [identity_map].
		// This is indistinguishable from a stale map entry, and it is also the
		// state a rig reaches one run after a wrong mint — so it refuses, and
		// the message must name the one-line city.toml edit that clears it
		// (that edit IS the operator override; opening on the non-canonical id
		// would key this rig's beads to an identity its backups do not carry).
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		writeCityTOMLForRig(t, cityDir, "my-rig", scopeRoot, canonicalID)
		if err := contract.WriteProjectIdentity(fsys.OSFS{}, scopeRoot, differentID); err != nil {
			t.Fatal(err)
		}
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, differentID)
		port, cleanup := startProjectIDTestServer(t, seedDatabaseProjectIDQueries(differentID)...)
		defer cleanup()
		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err == nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder succeeded with report %+v, want a canonical mismatch refusal", report)
		}
		for _, want := range []string{canonicalID, differentID, "human triage", "[identity_map]"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want it to mention %q", err, want)
			}
		}
		if report != (managedDoltProjectIDReport{}) {
			t.Fatalf("report = %+v, want zero report on refusal", report)
		}
		// Nothing may be rewritten by the refusal.
		assertProjectIdentityFile(t, scopeRoot, differentID)
		assertMetadataProjectID(t, metadataPath, differentID)
		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 1 || payloads[0].Source != "canonical_l3_mismatch" {
			t.Fatalf("events = %+v, want exactly one canonical_l3_mismatch", payloads)
		}
	})

	t.Run("case8_unreadable_city_toml_with_consistent_layers_opens_the_store", func(t *testing.T) {
		// city.toml is momentarily unreadable (city-config-reload pulls it every
		// 120s). With L1==L2==L3 agreeing there is nothing for reconcile to get
		// wrong, so a torn read must not fail this scope — otherwise one bad
		// read takes every managed store down at once, including scopes the map
		// never mentioned.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte("[[rigs]\nname = \"broken"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := contract.WriteProjectIdentity(fsys.OSFS{}, scopeRoot, canonicalID); err != nil {
			t.Fatal(err)
		}
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, canonicalID)
		port, cleanup := startProjectIDTestServer(t, seedDatabaseProjectIDQueries(canonicalID)...)
		defer cleanup()
		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err != nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder failed a consistent scope over an unreadable city.toml: %v", err)
		}
		if report.ProjectID != canonicalID || report.IdentityFileUpdated || report.MetadataUpdated {
			t.Fatalf("report = %+v, want the existing id and no writes", report)
		}
		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 1 || payloads[0].Source != "l0_read_error" {
			t.Fatalf("events = %+v, want exactly one l0_read_error so the unreadable map stays visible", payloads)
		}
	})

	t.Run("case6_city_toml_unreadable_fails_closed", func(t *testing.T) {
		// A malformed city.toml (e.g. mid-edit by city-config-reload) must not
		// let reconcile mint a fresh id for a rig whose canonical id may be
		// declared in the unreadable map.
		scopeRoot := t.TempDir()
		cityDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte("[[rigs]\nname = \"broken"), 0o644); err != nil {
			t.Fatal(err)
		}
		metadataPath := writeProjectIDMetadataFile(t, scopeRoot, "")
		port, cleanup := startProjectIDTestServer(t)
		defer cleanup()

		rec := &projectIdentityRecordingRecorder{}
		report, err := ensureManagedDoltProjectIDWithRecorder(metadataPath, "127.0.0.1", port, "root", "hq", cityDir, rec)
		if err == nil {
			t.Fatalf("ensureManagedDoltProjectIDWithRecorder succeeded with report %+v, want L0 read failure", report)
		}
		if !strings.Contains(err.Error(), "reading city identity map for "+scopeRoot) {
			t.Fatalf("error = %q, want it wrapped as a city identity map read failure", err)
		}
		if report != (managedDoltProjectIDReport{}) {
			t.Fatalf("report = %+v, want zero report on refusal", report)
		}
		assertProjectIdentityFileAbsent(t, scopeRoot)
		assertMetadataProjectID(t, metadataPath, "")
		assertDatabaseProjectIDAbsent(t, port)

		payloads := decodeProjectIdentityStampedPayloads(t, rec.records)
		if len(payloads) != 1 {
			t.Fatalf("emitted %d event(s), want exactly one l0_read_error: %+v", len(payloads), payloads)
		}
		if p := payloads[0]; p.Source != "l0_read_error" || p.Layer != "L0" || p.OldID != "" || p.NewID == "" || !strings.Contains(err.Error(), p.NewID) {
			t.Fatalf("event = %+v, want l0_read_error L0 carrying the read error text in new_id", p)
		}
	})
}

func assertProjectIdentityFileAbsent(t *testing.T, scopeRoot string) {
	t.Helper()
	got, ok, err := contract.ReadProjectIdentity(fsys.OSFS{}, scopeRoot)
	if err != nil {
		t.Fatalf("ReadProjectIdentity: %v", err)
	}
	if ok {
		t.Fatalf("identity project_id = %q, want absent", got)
	}
}

func assertDatabaseProjectIDAbsent(t *testing.T, port string) {
	t.Helper()
	db, err := managedDoltOpenDatabase("127.0.0.1", port, "root", "hq")
	if err != nil {
		t.Fatalf("managedDoltOpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, ok, err := readDatabaseProjectID(ctx, db)
	if err != nil {
		t.Fatalf("readDatabaseProjectID: %v", err)
	}
	if ok {
		t.Fatalf("database _project_id = %q, want absent", got)
	}
}

// MERGE INTENT (v1.4.0 resync): fork-only test helpers (absent upstream) whose
// definitions the merge dropped while keeping their call sites. Restored from
// fork/main so the package compiles.

func assertDatabaseProjectID(t *testing.T, port string, want string) {
	t.Helper()
	db, err := managedDoltOpenDatabase("127.0.0.1", port, "root", "hq")
	if err != nil {
		t.Fatalf("managedDoltOpenDatabase: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, ok, err := readDatabaseProjectID(ctx, db)
	if err != nil {
		t.Fatalf("readDatabaseProjectID: %v", err)
	}
	if !ok {
		t.Fatal("database project id missing")
	}
	if got != want {
		t.Fatalf("database _project_id = %q, want %q", got, want)
	}
}

func assertMetadataProjectID(t *testing.T, metadataPath string, want string) {
	t.Helper()
	got, err := readManagedMetadataProjectID(metadataPath)
	if err != nil {
		t.Fatalf("readManagedMetadataProjectID: %v", err)
	}
	if got != want {
		t.Fatalf("metadata project_id = %q, want %q", got, want)
	}
}

func assertProjectIdentityFile(t *testing.T, scopeRoot string, want string) {
	t.Helper()
	got, ok, err := contract.ReadProjectIdentity(fsys.OSFS{}, scopeRoot)
	if err != nil {
		t.Fatalf("ReadProjectIdentity: %v", err)
	}
	if !ok {
		t.Fatal("identity project id missing")
	}
	if got != want {
		t.Fatalf("identity project_id = %q, want %q", got, want)
	}
}

func decodeProjectIdentityStampedPayloads(t *testing.T, records []events.Event) []gcapi.ProjectIdentityStampedPayload {
	t.Helper()
	payloads := make([]gcapi.ProjectIdentityStampedPayload, 0, len(records))
	for i, record := range records {
		var payload gcapi.ProjectIdentityStampedPayload
		if err := json.Unmarshal(record.Payload, &payload); err != nil {
			t.Fatalf("unmarshal records[%d].Payload: %v", i, err)
		}
		payloads = append(payloads, payload)
	}
	return payloads
}
