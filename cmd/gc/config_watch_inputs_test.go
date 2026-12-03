package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gastownhall/gascity/internal/config"
)

// TestShouldIgnoreConfigWatchEventIgnoresVCSAgentAndScratchDirs: .git, .omc
// and .scratch churn constantly in a live city root (every git command, every
// agent tool write, every scratch file) and none of them is config. Matching is
// by path component, so look-alikes such as .gitignore or .github still count.
func TestShouldIgnoreConfigWatchEventIgnoresVCSAgentAndScratchDirs(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "city")
	roots := []string{normalizePathForCompare(root)}
	for _, path := range []string{
		filepath.Join(root, ".git"),
		filepath.Join(root, ".git", "index.lock"),
		filepath.Join(root, ".omc"),
		filepath.Join(root, ".omc", "state", "hud.json"),
		filepath.Join(root, ".scratch"),
		filepath.Join(root, ".scratch", "session", "probe.go"),
		filepath.Join(root, ".gc", "events.jsonl"),
		filepath.Join(root, ".beads", "issues.jsonl"),
	} {
		if !shouldIgnoreConfigWatchEvent(roots, path) {
			t.Errorf("shouldIgnoreConfigWatchEvent(%q) = false, want true", path)
		}
	}
	for _, path := range []string{
		filepath.Join(root, "city.toml"),
		filepath.Join(root, ".gitignore"),
		filepath.Join(root, ".github", "workflows", "ci.yml"),
		filepath.Join(root, ".scratchpad.toml"),
		filepath.Join(root, "agents", "mayor", "prompt.md"),
	} {
		if shouldIgnoreConfigWatchEvent(roots, path) {
			t.Errorf("shouldIgnoreConfigWatchEvent(%q) = true, want false", path)
		}
	}
}

// TestShouldIgnoreConfigWatchEventMatchesOnlyBelowTheRoot: an ignored name
// among a root's own ancestors says nothing about the root's contents. Below
// the root the names still count, and a nested root is judged from itself.
func TestShouldIgnoreConfigWatchEventMatchesOnlyBelowTheRoot(t *testing.T) {
	city := filepath.Join(string(filepath.Separator), "work", ".scratch", "session", "city")
	pack := filepath.Join(city, "packs", "shared")
	roots := []string{normalizePathForCompare(city), normalizePathForCompare(pack)}
	for _, path := range []string{
		city,
		filepath.Join(city, "city.toml"),
		filepath.Join(pack, "agents", "reviewer", "prompt.md"),
		filepath.Join(string(filepath.Separator), "elsewhere", ".git", "HEAD"),
	} {
		if shouldIgnoreConfigWatchEvent(roots, path) {
			t.Errorf("shouldIgnoreConfigWatchEvent(%q) = true, want false", path)
		}
	}
	for _, path := range []string{
		filepath.Join(city, ".git", "index.lock"),
		filepath.Join(city, ".scratch", "notes.md"),
		filepath.Join(pack, ".omc", "state.json"),
		filepath.Join(pack, "agents", ".scratch", "draft.md"),
	} {
		if !shouldIgnoreConfigWatchEvent(roots, path) {
			t.Errorf("shouldIgnoreConfigWatchEvent(%q) = false, want true", path)
		}
	}
}

// TestWatchConfigDirs_CityRootIgnoresFilesThatAreNotConfigInputs: the city root
// is watched shallowly, and fsnotify reports every entry in it. A root that has
// collected scratch files (one live city had ~1,900) otherwise wakes the
// reloader on each of their writes, and every reload re-parses the whole
// config. With Inputs listed, only those files, convention roots and anything
// under a recursive root count.
func TestWatchConfigDirs_CityRootIgnoresFilesThatAreNotConfigInputs(t *testing.T) {
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "city.toml")
	if err := os.WriteFile(tomlPath, []byte("[workspace]\nname = \"test\"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	stray := filepath.Join(dir, ".pr42_review_head.go")
	if err := os.WriteFile(stray, []byte("package scratch\n"), 0o644); err != nil {
		t.Fatalf("seed stray file: %v", err)
	}

	target := config.WatchTarget{
		Path:                dir,
		DiscoverConventions: true,
		Inputs: []string{
			tomlPath,
			filepath.Join(dir, "pack.toml"),
			filepath.Join(dir, "packs.lock"),
		},
	}
	var dirty atomic.Bool
	pokeCh := make(chan struct{}, 1)
	var stderr bytes.Buffer
	cleanup := watchConfigTargets([]config.WatchTarget{target}, testConfigDebounce, &dirty, newLegacyWake(pokeCh, nil), &stderr)
	defer cleanup()

	drain := func() {
		select {
		case <-pokeCh:
		default:
		}
		dirty.Store(false)
	}
	expectQuiet := func(what string) {
		t.Helper()
		select {
		case <-pokeCh:
			t.Fatalf("unexpected watcher poke after %s; stderr=%q", what, stderr.String())
		case <-time.After(250 * time.Millisecond):
		}
		if dirty.Load() {
			t.Fatalf("dirty flag set after %s; stderr=%q", what, stderr.String())
		}
	}
	expectPoke := func(what string) {
		t.Helper()
		awaitClose(t, pokeCh, "watcher poke after "+what)
		if !dirty.Load() {
			t.Fatalf("dirty flag not set after %s; stderr=%q", what, stderr.String())
		}
	}

	drain()
	if err := os.WriteFile(stray, []byte("package scratch // edited\n"), 0o644); err != nil {
		t.Fatalf("rewrite stray file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("new scratch\n"), 0o644); err != nil {
		t.Fatalf("create scratch file: %v", err)
	}
	expectQuiet("scratch files in the city root changed")

	// A listed input that did not exist yet still counts when it appears.
	drain()
	if err := os.WriteFile(filepath.Join(dir, "pack.toml"), []byte("[pack]\nname = \"test\"\nschema = 2\n"), 0o644); err != nil {
		t.Fatalf("create pack.toml: %v", err)
	}
	expectPoke("pack.toml was created")

	drain()
	if err := os.WriteFile(tomlPath, []byte("[workspace]\nname = \"test-v2\"\n"), 0o644); err != nil {
		t.Fatalf("rewrite city.toml: %v", err)
	}
	expectPoke("city.toml was rewritten")

	// Convention roots are not listed as Inputs but are still config.
	drain()
	if err := os.MkdirAll(filepath.Join(dir, "agents"), 0o755); err != nil {
		t.Fatalf("MkdirAll(agents): %v", err)
	}
	expectPoke("agents/ was created")
}

// TestConfigWatchInputs_DeclaredRootsAreNeverIgnored: a pack root the config
// declares (a rig include, a PackDirs or RigPackDirs entry) is a recursive
// target, but it may not exist yet when the watch starts, so it is not watched
// and its parent may be a filtered shallow directory. The entry that brings it
// into being, the root itself or a missing ancestor of it, must still count,
// or the reload that discovers the new root never runs. Any other entry of the
// filtered directory, a directory included, is still ignored.
func TestConfigWatchInputs_DeclaredRootsAreNeverIgnored(t *testing.T) {
	dir := t.TempDir()
	inputs := newConfigWatchInputs([]config.WatchTarget{
		{
			Path:                dir,
			DiscoverConventions: true,
			Inputs:              []string{filepath.Join(dir, "city.toml")},
		},
		{Path: filepath.Join(dir, "rig-pack"), Recursive: true},
		{Path: filepath.Join(dir, "packs", "shared"), Recursive: true},
	})

	for _, path := range []string{
		filepath.Join(dir, "city.toml"),
		filepath.Join(dir, "rig-pack"),
		filepath.Join(dir, "packs"),
	} {
		if inputs.ignores(path) {
			t.Errorf("ignores(%q) = true, want false", path)
		}
	}
	for _, path := range []string{
		filepath.Join(dir, "notes.txt"),
		filepath.Join(dir, "scratch-dir"),
		filepath.Join(dir, "rig-pack.bak"),
	} {
		if !inputs.ignores(path) {
			t.Errorf("ignores(%q) = false, want true", path)
		}
	}
}

// TestWatchConfigDirs_CreatingDeclaredPackRootUnderFilteredCityRootPokes: a
// rig include that names a directory under the city root which does not exist
// yet, under a name that is not a convention root, must wake the reloader when
// the directory is created, so the reload can discover and watch it. The city
// root lists Inputs, so this is the case the Inputs filter must not swallow.
func TestWatchConfigDirs_CreatingDeclaredPackRootUnderFilteredCityRootPokes(t *testing.T) {
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "city.toml")
	if err := os.WriteFile(tomlPath, []byte("[workspace]\nname = \"test\"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	packRoot := filepath.Join(dir, "rig-pack")

	var dirty atomic.Bool
	pokeCh := make(chan struct{}, 1)
	var stderr bytes.Buffer
	cleanup := watchConfigTargets([]config.WatchTarget{
		{
			Path:                dir,
			DiscoverConventions: true,
			Inputs: []string{
				tomlPath,
				filepath.Join(dir, "pack.toml"),
				filepath.Join(dir, "packs.lock"),
			},
		},
		{Path: packRoot, Recursive: true},
	}, testConfigDebounce, &dirty, newLegacyWake(pokeCh, nil), &stderr)
	defer cleanup()

	select {
	case <-pokeCh:
	default:
	}
	dirty.Store(false)

	if err := os.Mkdir(packRoot, 0o755); err != nil {
		t.Fatalf("Mkdir(rig-pack): %v", err)
	}
	awaitClose(t, pokeCh, "watcher poke after the declared pack root was created")
	if !dirty.Load() {
		t.Fatalf("dirty flag not set after the declared pack root was created; stderr=%q", stderr.String())
	}
}

// TestWatchConfigDirs_RootUnderIgnoredAncestorIsWatched: the ignored names
// (.git, .omc, .scratch, .gc, .beads) count only below a watch target's root.
// A city whose own directory sits under one of them, such as a city an agent
// built in its scratch space, must still reload on its config and still watch
// the subdirectories of its pack roots.
func TestWatchConfigDirs_RootUnderIgnoredAncestorIsWatched(t *testing.T) {
	city := filepath.Join(t.TempDir(), ".scratch", "session", "city")
	nested := filepath.Join(city, "packs", "shared", "agents", "reviewer")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", nested, err)
	}
	tomlPath := filepath.Join(city, "city.toml")
	if err := os.WriteFile(tomlPath, []byte("[workspace]\nname = \"test\"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}

	var dirty atomic.Bool
	pokeCh := make(chan struct{}, 1)
	var stderr bytes.Buffer
	cleanup := watchConfigTargets([]config.WatchTarget{
		{Path: city, DiscoverConventions: true, Inputs: []string{tomlPath}},
		{Path: filepath.Join(city, "packs", "shared"), Recursive: true},
	}, testConfigDebounce, &dirty, newLegacyWake(pokeCh, nil), &stderr)
	defer cleanup()

	drain := func() {
		select {
		case <-pokeCh:
		default:
		}
		dirty.Store(false)
	}
	expectPoke := func(what string) {
		t.Helper()
		awaitClose(t, pokeCh, "watcher poke after "+what)
		if !dirty.Load() {
			t.Fatalf("dirty flag not set after %s; stderr=%q", what, stderr.String())
		}
	}

	drain()
	if err := os.WriteFile(tomlPath, []byte("[workspace]\nname = \"test-v2\"\n"), 0o644); err != nil {
		t.Fatalf("rewrite city.toml: %v", err)
	}
	expectPoke("city.toml was rewritten")

	drain()
	if err := os.WriteFile(filepath.Join(nested, "prompt.md"), []byte("review\n"), 0o644); err != nil {
		t.Fatalf("write nested pack file: %v", err)
	}
	expectPoke("a file in a pre-existing pack subdirectory was written")
}

// TestConfigWatchSkipsImportedPackCacheContents: an imported pack is a
// recursive watch target under <GC_HOME>/cache/repos/<key>, and GC_HOME is
// normally ~/.gc. A cache directory is keyed by commit and never changes in
// place (an update arrives through packs.lock at the city root), so watching
// its tree costs one descriptor per directory for nothing, and runtime writes
// in it (.pyc) would wake the reloader. Below the root itself, nothing of it
// is watched and no event in it counts.
func TestConfigWatchSkipsImportedPackCacheContents(t *testing.T) {
	cached := filepath.Join(t.TempDir(), ".gc", "cache", "repos", "0123abcd")
	sub := filepath.Join(cached, "agents", "reviewer")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", sub, err)
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatalf("fsnotify.NewWatcher: %v", err)
	}
	t.Cleanup(func() { _ = watcher.Close() })
	var stderr bytes.Buffer
	if !newConfigWatchRegistrar(watcher, &stderr).addPath(cached, true, make(chan struct{})) {
		t.Fatalf("addPath(%s) failed; stderr=%q", cached, stderr.String())
	}
	for _, watched := range watcher.WatchList() {
		if !samePath(watched, cached) {
			t.Errorf("watching %s below the cached pack root %s", watched, cached)
		}
	}
	roots := []string{normalizePathForCompare(cached)}
	if event := filepath.Join(sub, "prompt.md"); !shouldIgnoreConfigWatchEvent(roots, event) {
		t.Errorf("shouldIgnoreConfigWatchEvent(%q) = false, want true for a cached pack's contents", event)
	}
}
