package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// listRefusingStopStore refuses every session listing with err.
type listRefusingStopStore struct {
	beads.Store
	err error
}

func (s *listRefusingStopStore) ListByLabel(string, int, ...beads.QueryOpt) ([]beads.Bead, error) {
	return nil, s.err
}

// A standalone gc stop whose store refuses its first read confirms the stop
// under a MIGRATION-FREEZE only when the refusal is the freeze denial itself
// (ga-s69mk.2: the schema-window stop sequence needs a confirmed stop of a
// frozen city). A freeze marker merely present proves nothing about the
// refusal: with the managed Dolt up, a frozen city's reads still reach it and
// can fail for any other reason (here bd 1.4 refusing a store still at the 1.3
// schema, #9903). That refusal leaves the check of starts left creating
// unread, so the stop stays unconfirmed, frozen city or not.
func TestCmdStopBodyConfirmsADroppedStoreOnlyOnTheFreezeDenial(t *testing.T) {
	for _, tc := range []struct {
		name          string
		refusal       func(cityDir string) error
		wantConfirmed bool
		want          string
	}{
		{
			name: "freeze denial",
			refusal: func(cityDir string) error {
				return fmt.Errorf("bd list: %w", &implicitRecoveryDeniedError{cityPath: cityDir, reason: implicitRecoveryFreezeReason, next: "clear the freeze marker once the migration window closes"})
			},
			wantConfirmed: true,
			want:          "gc stop: warning: did not check for sessions left creating by an interrupted start",
		},
		{
			name:    "other refusal under a freeze marker",
			refusal: func(string) error { return errStopStoreSchemaRefusal },
			want:    "gc stop: could not check for sessions left creating by an interrupted start, so they may still be running",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := &config.City{
				Workspace: config.Workspace{Name: "frozen-store-city"},
				Beads:     config.BeadsConfig{Provider: "file"},
				Daemon:    config.DaemonConfig{ShutdownTimeout: "0s"},
				Agents:    []config.Agent{{Name: "worker", StartCommand: "sleep 1"}},
			}
			writeStopLifecycleCityConfig(t, cityDir, cfg)
			// The city is frozen in both cases: only the refusal differs.
			installGateSeams(t, &gateSeams{liveness: controllerLivenessStopped, frozen: true})

			store := &listRefusingStopStore{Store: beads.NewMemStore(), err: tc.refusal(cityDir)}
			oldOpen := openCityStoreForStop
			t.Cleanup(func() { openCityStoreForStop = oldOpen })
			openCityStoreForStop = func(string) (beads.Store, error) { return store, nil }

			// An attested runtime, so the recorded-session sweep is not what
			// leaves the stop unconfirmed: only the check of starts left
			// creating depends on the refusal.
			sp := runtime.NewFake()
			orphan := "frozen-store-city-orphan"
			if err := sp.Start(context.Background(), orphan, runtime.Config{}); err != nil {
				t.Fatal(err)
			}
			oldBuild, oldOpenProviderStore := buildSessionProviderByName, openSessionProviderStore
			t.Cleanup(func() { buildSessionProviderByName, openSessionProviderStore = oldBuild, oldOpenProviderStore })
			buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
				return sp, nil
			}
			openSessionProviderStore = func(string) (beads.Store, error) { return store, nil }
			overrideShutdownBeadsProviderForStop(t, func(string) error { return nil })

			var stdout, stderr lockedBuffer
			code := cmdStopBody(cityDir, cfg, false, &stdout, &stderr)

			errText := stderr.String()
			if sp.IsRunning(orphan) {
				t.Fatalf("session %q still running after gc stop; stderr=%q", orphan, errText)
			}
			confirmed := code == 0 && strings.Contains(stdout.String(), "City stopped.")
			if confirmed != tc.wantConfirmed {
				t.Fatalf("cmdStopBody() = %d, stdout = %q: confirmed = %v, want %v; stderr=%q", code, stdout.String(), confirmed, tc.wantConfirmed, errText)
			}
			if !strings.Contains(errText, tc.want) {
				t.Fatalf("stderr does not report %q; stderr=%q", tc.want, errText)
			}
		})
	}
}
