package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMakeDryRunPackageListsAreNonEmpty is a regression guard: when go list
// succeeds, MAC_UNIT_PKGS and UNIT_COVER_PKGS_NONCMDGC must expand to its
// package list and not trip the empty-list guard. go list is shimmed because
// a repo-wide go list cannot run in the Bazel test sandbox (the embed
// patterns resolve to symlinks there). See ga-1qp5qo.
func TestMakeDryRunPackageListsAreNonEmpty(t *testing.T) {
	repoRoot := repoRoot(t)
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("look up go: %v", err)
	}
	const pkg = "github.com/gastownhall/gascity/internal/fsys"
	// workladder is in the Linux cover sweep but not the Mac one
	// (ga-05vt3.67): its property sims outrun the Mac sweep's timeout and it
	// is standard library only, so darwin adds no coverage.
	const workladder = "github.com/gastownhall/gascity/internal/workladder"
	// The heavy real-dolt/bd-subprocess pair (vp-9iihu): excluded from the
	// Mac unit sweep (its -timeout 15m per-package ceiling is what the pair
	// breaches under -p=4 on the 3-vCPU runners) but kept in the Linux cover
	// sweep, like workladder. test-mac's second recipe line runs them under
	// their own -timeout 25m via the static MAC_HEAVY_PKGS list, which the
	// ./-form assertions below pin.
	const dolt = "github.com/gastownhall/gascity/examples/bd/dolt"
	const api = "github.com/gastownhall/gascity/internal/api"

	for _, target := range []string{"test-mac", "test-cover-noncmdgc"} {
		t.Run(target, func(t *testing.T) {
			binDir := t.TempDir()
			writeExecutable(t, filepath.Join(binDir, "go"), "#!/usr/bin/env sh\n"+
				"if [ \"$1\" = \"list\" ]; then\n"+
				"  echo "+pkg+"\n"+
				"  echo "+workladder+"\n"+
				"  echo "+dolt+"\n"+
				"  echo "+api+"\n"+
				"  exit 0\n"+
				"fi\n"+
				"exec \""+realGo+"\" \"$@\"\n")

			cmd := exec.Command("make", "--no-print-directory", "-n", target)
			cmd.Dir = repoRoot
			cmd.Env = append(os.Environ(),
				"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("make -n %s failed: %v\n%s", target, err, out)
			}
			if !strings.Contains(string(out), pkg) {
				t.Fatalf("make -n %s produced an empty package list:\n%s", target, out)
			}
			// Excluded from test-mac, kept in test-cover-noncmdgc (Linux).
			for _, excluded := range []string{workladder, dolt, api} {
				if wantExcluded := target == "test-mac"; strings.Contains(string(out), excluded) == wantExcluded {
					t.Fatalf("make -n %s lists %s = %t, want excluded = %t:\n%s", target, excluded, !wantExcluded, wantExcluded, out)
				}
			}
			// The sweep alone would silently drop the pair's darwin coverage:
			// test-mac's heavy line must always be in the recipe.
			if target == "test-mac" {
				for _, heavy := range []string{"./examples/bd/dolt", "./internal/api"} {
					if !strings.Contains(string(out), heavy) {
						t.Fatalf("make -n test-mac lost the heavy-pair line (no %s):\n%s", heavy, out)
					}
				}
			}
		})
	}
}

// TestMakeDryRunFailsLoudlyWhenGoListFails is the RED target for ga-1qp5qo:
// MAC_UNIT_PKGS (Makefile) and UNIT_COVER_PKGS_NONCMDGC (Makefile)
// compute their package lists via $(shell go list ...), evaluated outside
// the recipe's env -i TEST_ENV wrapper. $(shell ...) swallows a non-zero
// exit and yields an empty variable, so a broken `go list` today silently
// produces `go test`/`go test -coverprofile=...` with zero package
// arguments and make still exits 0 -- confirmed locally via a PATH shim
// that fails only `go list`. A target that intends to test N packages must
// never run go test with zero package arguments; it must fail the build
// instead.
func TestMakeDryRunFailsLoudlyWhenGoListFails(t *testing.T) {
	repoRoot := repoRoot(t)
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("look up go: %v", err)
	}

	for _, target := range []string{"test-mac", "test-cover-noncmdgc"} {
		t.Run(target, func(t *testing.T) {
			tmp := t.TempDir()
			binDir := filepath.Join(tmp, "bin")
			if err := os.Mkdir(binDir, 0o755); err != nil {
				t.Fatalf("mkdir bin: %v", err)
			}
			writeExecutable(t, filepath.Join(binDir, "go"), "#!/usr/bin/env sh\n"+
				"if [ \"$1\" = \"list\" ]; then\n"+
				"  exit 1\n"+
				"fi\n"+
				"exec \""+realGo+"\" \"$@\"\n")

			cmd := exec.Command("make", "--no-print-directory", "-n", target)
			cmd.Dir = repoRoot
			cmd.Env = append(os.Environ(),
				"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("make -n %s must fail loudly when go list fails, but exited 0:\n%s", target, out)
			}
			if !strings.Contains(string(out), "resolved to an empty package list") {
				t.Fatalf("make -n %s failed, but not via the empty-package-list guard:\n%s", target, out)
			}
		})
	}
}
