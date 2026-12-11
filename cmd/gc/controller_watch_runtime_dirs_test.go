package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
)

// TestWatchConfigDirs_RecursiveRootIgnoresRuntimeDirs asserts that the
// recursive config-watch walk skips the ecosystem/runtime directories every
// other pack-tree walk in this repo already skips.
//
// A recursive WatchTarget (a local-git-repo import, or a rig whose import
// source is the repo root) would otherwise register a watch on every
// directory under .git/, node_modules/ and __pycache__/, and every write
// inside them (a commit, a fetch, an index.lock) would reach the event loop,
// mark the config dirty, and drive a full config reload plus a watcher
// restart. shouldIgnoreConfigWatchEvent ignores .gc and .beads at any depth
// and configWatchIgnoredDirs below a watch root. isIgnoredPackRuntimePath
// (internal/config/pack.go) and the lint walk in cmd/gc/cmd_lint.go also skip
// most of these directories.
func TestWatchConfigDirs_RecursiveRootIgnoresRuntimeDirs(t *testing.T) {
	root := t.TempDir()
	packFile := filepath.Join(root, "pack.toml")
	if err := os.WriteFile(packFile, []byte("[pack]\nname = \"p\"\nschema = 1\n"), 0o644); err != nil {
		t.Fatalf("seed pack.toml: %v", err)
	}

	// Runtime/ecosystem subtrees that a real local-repo import carries.
	runtimeDirs := map[string]string{
		"git":         filepath.Join(root, ".git", "objects", "ab"),
		"node":        filepath.Join(root, "node_modules", "left-pad", "lib"),
		"pycache":     filepath.Join(root, "__pycache__"),
		"nestedCache": filepath.Join(root, "skills", "s", "node_modules", "dep"),
	}
	for name, dir := range runtimeDirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "seed"), []byte("seed\n"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	watchRoots := []string{normalizePathForCompare(root)}
	// Unit-level: every runtime path must be classified as ignorable, the way
	// .gc/.beads already are.
	for name, dir := range runtimeDirs {
		probe := filepath.Join(dir, "seed")
		if !shouldIgnoreConfigWatchEvent(watchRoots, probe) {
			t.Errorf("shouldIgnoreConfigWatchEvent(%q) = false, want true (%s)", probe, name)
		}
	}
	if shouldIgnoreConfigWatchEvent(watchRoots, packFile) {
		t.Fatalf("shouldIgnoreConfigWatchEvent(%q) = true, want false", packFile)
	}

	var dirty atomic.Bool
	pokeCh := make(chan struct{}, 1)
	var stderr bytes.Buffer
	cleanup := watchConfigTargets([]config.WatchTarget{{Path: root, Recursive: true}}, testConfigDebounce, &dirty, newLegacyWake(pokeCh, nil), &stderr)
	defer cleanup()

	// Behavioral: writes inside the runtime subtrees must not poke the
	// controller or mark the config dirty.
	for name, dir := range runtimeDirs {
		select {
		case <-pokeCh:
		default:
		}
		dirty.Store(false)

		if err := os.WriteFile(filepath.Join(dir, "seed"), []byte("changed\n"), 0o644); err != nil {
			t.Fatalf("rewrite %s: %v", name, err)
		}
		// Negative-assertion window: asserts no watcher poke arrives (ga-57b2dk exclusion).
		select {
		case <-pokeCh:
			t.Errorf("unexpected watcher poke after write under %s; stderr=%q", name, stderr.String())
		case <-time.After(250 * time.Millisecond):
		}
		if dirty.Load() {
			t.Errorf("dirty flag set after write under %s; stderr=%q", name, stderr.String())
		}
	}

	// Control: the watcher is live — a real pack edit still pokes. Without
	// this the negative assertions above would pass on a dead watcher.
	select {
	case <-pokeCh:
	default:
	}
	dirty.Store(false)
	if err := os.WriteFile(packFile, []byte("[pack]\nname = \"p2\"\nschema = 1\n"), 0o644); err != nil {
		t.Fatalf("rewrite pack.toml: %v", err)
	}
	awaitClose(t, pokeCh, "watcher poke after pack.toml edit")
	if !dirty.Load() {
		t.Fatalf("dirty flag not set after pack.toml edit; stderr=%q", stderr.String())
	}
}
