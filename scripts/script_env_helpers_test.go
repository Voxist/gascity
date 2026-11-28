// Helpers shared between fast-tier and integration-tagged test files in this
// package; must stay untagged so both build shapes see them (ga-4h8bu split).

package scripts_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func replaceScriptEnv(env []string, key, value string) []string {
	prefix := key + "="
	result := env[:0]
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return append(result, key+"="+value)
}

func scriptCommand(repoRoot, name string, args ...string) *exec.Cmd {
	return exec.Command(filepath.Join(repoRoot, "scripts", name), args...)
}

func assertFieldsInOrder(t *testing.T, fields string, want ...string) {
	t.Helper()
	allFields := strings.Fields(fields)
	next := 0
	for _, field := range allFields {
		if field == want[next] {
			next++
			if next == len(want) {
				return
			}
		}
	}
	t.Fatalf("fields are not in required order %v:\n%s", want, fields)
}

func countExactField(fields, want string) int {
	count := 0
	for _, field := range strings.Fields(fields) {
		if field == want {
			count++
		}
	}
	return count
}

type observableTimingArtifact struct {
	Schema     int                    `json:"schema"`
	ShardID    string                 `json:"shard_id"`
	Variant    string                 `json:"variant"`
	CommitSHA  string                 `json:"commit_sha"`
	Workflow   string                 `json:"workflow"`
	RunID      string                 `json:"run_id"`
	RunAttempt string                 `json:"run_attempt"`
	Job        string                 `json:"job"`
	Runner     observableTimingRunner `json:"runner"`
	Units      []observableTimingUnit `json:"units"`
}

type observableTimingRunner struct {
	Label    string `json:"label"`
	Name     string `json:"name"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	CPUCount int    `json:"cpu_count"`
}

type observableTimingUnit struct {
	UnitID          string  `json:"unit_id"`
	Kind            string  `json:"kind"`
	Package         string  `json:"package"`
	Test            string  `json:"test"`
	Subtest         string  `json:"subtest"`
	Outcome         string  `json:"outcome"`
	DurationSeconds float64 `json:"duration_seconds"`
}

func makeCommand(args ...string) *exec.Cmd {
	return testCommand("make", args...)
}

func testCommand(name string, args ...string) *exec.Cmd {
	return exec.Command(name, args...)
}

func makeTargetBody(t *testing.T, makefile, target string) string {
	t.Helper()
	prefix := target + ":"
	start := strings.Index(makefile, "\n"+prefix)
	if start >= 0 {
		start++
	} else if strings.HasPrefix(makefile, prefix) {
		start = 0
	}
	if start < 0 {
		t.Fatalf("Makefile has no %s target", target)
	}
	body := makefile[start:]
	if next := strings.Index(body, "\n## "); next >= 0 {
		body = body[:next]
	}
	return body
}

// goEnvValue returns `go env <key>` for the toolchain under test. Shared across
// the tag boundary (the fork's scripts-package split, d8f911616): upstream added
// it inside the now integration-tagged go_test_observable_test.go, and the
// untagged git_test_env_test.go also calls it.
func goEnvValue(t *testing.T, key string) string {
	t.Helper()
	out, err := exec.Command("go", "env", key).Output()
	if err != nil {
		t.Fatalf("go env %s: %v", key, err)
	}
	return strings.TrimSpace(string(out))
}

func filteredMakefileCGOTestEnv() []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "CGO_") {
			continue
		}
		filtered = append(filtered, entry)
	}
	// The Makefile's CGO probes invoke `go env`; with an isolated HOME that
	// would download a toolchain into t.TempDir(), whose read-only module
	// cache files then defeat TempDir cleanup. Pin the local toolchain and
	// keep any module-cache writes out of the temp home.
	return append(filtered,
		"GOTOOLCHAIN=local",
		"GOMODCACHE="+filepath.Join(os.TempDir(), "gc-makefile-cgo-gomodcache"),
	)
}

func runGitFixtureCommands(t *testing.T, repo string, env []string, commands ...string) string {
	t.Helper()
	makefile := filepath.Join(t.TempDir(), "git-fixture.mk")
	var body strings.Builder
	body.WriteString(".PHONY: run\nrun:\n")
	for _, command := range commands {
		body.WriteString("\t@")
		body.WriteString(command)
		body.WriteByte('\n')
	}
	writeTestFile(t, makefile, body.String())
	cmd := makeCommand("--no-print-directory", "-C", repo, "-f", makefile, "run")
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run Git fixture command: %v\n%s", err, output)
	}
	return string(output)
}

// framedCallRecorder is a fake tool that appends each invocation's arguments,
// NUL-framed, to the log file named by logEnv.
func framedCallRecorder(logEnv string) string {
	return `#!/bin/sh
set -eu
: "${` + logEnv + `:?}"
printf 'CALL\000' >> "$` + logEnv + `"
for arg in "$@"; do
  printf 'ARG\000%s\000' "$arg" >> "$` + logEnv + `"
done
printf 'END\000' >> "$` + logEnv + `"
`
}

func readFramedCalls(t *testing.T, path, label string) [][]string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read fake %s log: %v", label, err)
	}
	if len(body) == 0 {
		return nil
	}
	fields := bytes.Split(body, []byte{0})
	if len(fields) > 0 && len(fields[len(fields)-1]) == 0 {
		fields = fields[:len(fields)-1]
	}
	calls := make([][]string, 0)
	for index := 0; index < len(fields); {
		if string(fields[index]) != "CALL" {
			t.Fatalf("malformed fake %s log token %q at %d", label, fields[index], index)
		}
		index++
		call := make([]string, 0)
		for {
			if index >= len(fields) {
				t.Fatalf("unterminated fake %s call", label)
			}
			switch string(fields[index]) {
			case "END":
				index++
				calls = append(calls, call)
				goto nextCall
			case "ARG":
				if index+1 >= len(fields) {
					t.Fatalf("missing fake %s argument after token %d", label, index)
				}
				call = append(call, string(fields[index+1]))
				index += 2
			default:
				t.Fatalf("malformed fake %s call token %q at %d", label, fields[index], index)
			}
		}
	nextCall:
		continue
	}
	return calls
}

func requireFramedCalls(t *testing.T, label string, got, want [][]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s calls = %v, want %v", label, got, want)
		return
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Errorf("%s call %d = %v, want %v", label, i, got[i], want[i])
		}
	}
}
