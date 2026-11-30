package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/pidutil"
	"github.com/gastownhall/gascity/internal/processgroup"
)

const (
	processArgsPSTimeout = 10 * time.Second
	lsofCommandTimeout   = 2 * time.Second
	// processCWDLsofTimeout bounds the darwin cwd read. It gets ps's budget,
	// not lsof's usual one: a read that misses its deadline leaves ownership
	// undecided, which fails the stop, probe and start paths that reach it,
	// and gc-started servers are decided from their --config argument before
	// the cwd is ever read.
	processCWDLsofTimeout = processArgsPSTimeout
)

// errManagedDoltIdentityUnavailable reports that a managed Dolt process's
// ownership could not be established.
//
// It is distinct from "this process is not ours". Ownership gates destructive
// work — killing a PID, clearing the recorded runtime state, declaring a data
// directory released — and for each of those, "not ours" and "cannot tell" have
// opposite safe outcomes. Collapsing the second into the first is what lets a
// stop report success while the server keeps running.
var errManagedDoltIdentityUnavailable = errors.New("managed dolt process identity unavailable")

type managedDoltProcessInspection struct {
	ManagedPID              int
	ManagedSource           string
	ManagedOwned            bool
	ManagedDeletedInodes    bool
	PortHolderPID           int
	PortHolderOwned         bool
	PortHolderDeletedInodes bool

	// OwnershipErr is non-nil when a live PID was found but its ownership
	// could not be decided. The Owned booleans are then meaningless and must
	// not be read as "not owned".
	OwnershipErr error
}

func inspectManagedDoltProcess(cityPath, port string) (managedDoltProcessInspection, error) {
	if err := managedDoltNativeIdentitySupported(); err != nil {
		return managedDoltProcessInspection{}, err
	}
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		return managedDoltProcessInspection{}, err
	}
	info := inspectManagedDoltProcessWithLayout(layout, port, true)
	return info, info.OwnershipErr
}

func inspectManagedDoltProcessWithLayout(layout managedDoltRuntimeLayout, port string, removeStalePIDFile bool) managedDoltProcessInspection {
	info := managedDoltProcessInspection{}
	info.ManagedPID, info.ManagedSource = findManagedDoltPIDWithOptions(layout, port, removeStalePIDFile)
	if info.ManagedPID > 0 {
		var err error
		info.ManagedOwned, info.ManagedDeletedInodes, err = inspectManagedDoltOwnership(info.ManagedPID, layout)
		info.OwnershipErr = errors.Join(info.OwnershipErr, err)
	}
	// Pick the holder that PASSES the ownership check, not whichever sorts
	// first. lsof and /proc report several pids for one port number because the
	// same port on a different local address (127.0.0.1 vs ::1) is a distinct
	// bind, so deriving ownership from element [0] reports a live managed Dolt
	// as not running whenever a stranger sorts first — dolt_probe_managed.go
	// computes Running from PortHolderOwned, and dolt_stop_managed.go then
	// declines to select that server as the terminate target.
	//
	// When no holder is owned, the managed PID is reported if it is among the
	// holders (findPortHolderPID's candidate preference), else the first one,
	// so the diagnostic keeps naming a real occupant of the port.
	//
	// Select with the CHEAP predicate, then inspect once. inspectManagedDoltOwnership
	// polls for up to 500ms (at 25ms, forking lsof each pass on darwin) whenever a
	// pid is NOT owned, so calling it per holder burned up to N x 500ms and ~20 lsof
	// forks per stranger before reaching the real server — on the interactive
	// `gc dolt probe` / `gc dolt stop` paths, in exactly the multi-holder case this
	// exists to handle. A holder whose ownership cannot be decided is not
	// selected here; if it is the one reported, the inspection below records
	// the error.
	if holders := portHolderPIDs(port); len(holders) > 0 {
		chosen := 0
		for _, pid := range holders {
			if owned, err := managedDoltProcessOwnedWithStateDir(pid, layout, layout.DataDir); err == nil && owned {
				chosen = pid
				break
			}
		}
		if chosen == 0 {
			chosen = holders[0]
			if info.ManagedPID > 0 && slices.Contains(holders, info.ManagedPID) {
				chosen = info.ManagedPID
			}
		}
		info.PortHolderPID = chosen
		var err error
		info.PortHolderOwned, info.PortHolderDeletedInodes, err = inspectManagedDoltOwnership(chosen, layout)
		info.OwnershipErr = errors.Join(info.OwnershipErr, err)
	}
	return info
}

func findManagedDoltPID(layout managedDoltRuntimeLayout, port string) (int, string) {
	return findManagedDoltPIDWithOptions(layout, port, true)
}

func findManagedDoltPIDWithOptions(layout managedDoltRuntimeLayout, port string, removeStalePIDFile bool) (int, string) {
	if pid := managedPIDFromPIDFileWithOptions(layout.PIDFile, removeStalePIDFile); pid > 0 {
		return pid, "pid-file"
	}
	// Only an OWNED holder counts as the managed pid. An arbitrary holder with
	// no ownership check named an unrelated stranger as managed_pid while
	// ManagedSource claimed "port-holder", and short-circuited the ps-based
	// lookups below that would have found the real server. When no holder is
	// owned, fall through to them.
	//
	// But an UNOWNED holder is still reported when no owned one exists. A
	// process squatting on the managed port with our data-dir files open — a
	// stale or foreign server — is exactly what the deleted-inode / not-reusable
	// checks downstream exist to catch, and they need a pid to inspect. Dropping
	// it here would hide that condition, not fix it.
	if holders := portHolderPIDs(port); len(holders) > 0 {
		for _, pid := range holders {
			// An undecided ownership read (err != nil) is not an owned one.
			if owned, err := managedDoltProcessOwnedWithStateDir(pid, layout, layout.DataDir); err == nil && owned {
				return pid, "port-holder"
			}
		}
		return holders[0], "port-holder"
	}
	if pid := managedPIDFromPSByConfig(layout.ConfigFile); pid > 0 {
		return pid, "config"
	}
	if pid := managedPIDFromPSByDataDir(layout.DataDir); pid > 0 {
		return pid, "data-dir"
	}
	return 0, ""
}

func managedPIDFromPIDFileWithOptions(pidFile string, removeStale bool) int {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || !pidAlive(pid) {
		if removeStale {
			_ = os.Remove(pidFile)
		}
		return 0
	}
	return pid
}

// findPortHolderPID returns one live process listening on port, for callers
// that are trying to DISCOVER the holder (see findManagedDoltPID). candidates
// are PIDs the caller expects to own it (e.g. the PID recorded in runtime
// state); a candidate among the holders is returned in preference to whichever
// holder the probe lists first. A caller asking whether one PARTICULAR process
// holds the port must use portHeldByPID instead — see portHolderPIDs for why
// the difference matters.
func findPortHolderPID(port string, candidates ...int) int {
	pids := portHolderPIDs(port)
	if len(pids) == 0 {
		return 0
	}
	for _, pid := range candidates {
		if pid > 0 && slices.Contains(pids, pid) {
			return pid
		}
	}
	return pids[0]
}

// portHolderPIDs returns every live process listening on port, in the order the
// underlying mechanism reports them.
//
// A port NUMBER can be held by more than one process at the same time: the same
// number bound to different local addresses (127.0.0.1 and ::1, or a second
// interface address) is a distinct bind that the kernel accepts, and the
// concurrent test shards hit this routinely because they all draw ephemeral
// ports from one small shared range. Collapsing that set to a single arbitrary
// element and comparing it for equality against a known PID is therefore wrong
// in both directions, and the failure is silent: a live managed Dolt whose port
// number happened to collide with an unrelated listener elsewhere on the box
// was reported as not owning its own port, and the caller fell back to a stale
// port. That is ga-yeyt3.
func portHolderPIDs(port string) []int {
	pids, _ := portHolderPIDsKnown(port)
	return pids
}

// portHolderPIDsKnown is portHolderPIDs plus whether the answer is trustworthy.
//
// known distinguishes "checked, nobody listens" (a real, usable negative) from
// "could not check" (no answer at all). The two used to be collapsed, and it
// cut both ways: an unused port read as unknown, so a live-but-not-listening
// pid could not be classified stale; and a port whose LISTEN rows exist but
// whose owning pid's /proc fd directory is unreadable (a different uid) read as
// a confident "nobody", skipping the lsof fallback and letting a rig-port repin
// proceed over a live server.
func portHolderPIDsKnown(port string) ([]int, bool) {
	port = strings.TrimSpace(port)
	if port == "" {
		return nil, false
	}
	if pids, checked := portHolderPIDsFromProc(port); checked {
		return pids, true
	}
	return portHolderPIDsFromLsof(port)
}

// portHeldByPID reports whether pid is among the processes listening on port.
// known is false when no holder could be determined at all — an empty listing,
// or a probe that failed — which callers must not confuse with "someone else
// holds it".
func portHeldByPID(port string, pid int) (held, known bool) {
	if pid <= 0 {
		return false, false
	}
	pids, known := portHolderPIDsKnown(port)
	if !known {
		return false, false
	}
	return slices.Contains(pids, pid), true
}

func portHolderPIDsFromLsof(port string) ([]int, bool) {
	return portHolderPIDsFromLsofWithTimeout(lsofCommandTimeout, port)
}

// portHolderPIDsFromLsofWithTimeout is portHolderPIDsFromLsof with the lsof
// deadline injectable, so the timeout path can be driven in a test.
//
// The distinction it preserves: lsof exiting non-zero because NOTHING MATCHED
// is a checked, complete, empty listing — a real negative. lsof being killed
// at its deadline is not a listing at all. lsofOutputWithTimeout reports the
// latter as an error wrapping context.DeadlineExceeded precisely so callers can
// tell a truncated result from a complete one; collapsing both into "known:
// nobody holds it" turned a starved probe into a confident wrong answer — the
// same shape as the ps liveness bug, one layer over.
func portHolderPIDsFromLsofWithTimeout(timeout time.Duration, port string) ([]int, bool) {
	if _, err := exec.LookPath("lsof"); err != nil {
		return nil, false
	}
	// -w suppresses lsof's WARNING lines (unreadable filesystems, stat
	// failures on entries it walks past). Those go to stderr and can make lsof
	// exit non-zero even when the listing itself is complete — which the
	// classifier below would read as a failed probe. doltorphan's runLsofW
	// passes -w for the same reason; with it, a non-empty stderr means a real
	// error, not a warning about some unrelated mount.
	out, err := lsofOutputWithTimeout(timeout, "-w", "-nP", "-iTCP:"+port, "-sTCP:LISTEN", "-t")
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, false
	}
	if err == nil {
		if pids := pidsFromLsofPIDList(string(out)); len(pids) > 0 {
			return pids, true
		}
	}

	out, err = lsofOutputWithTimeout(timeout, "-w", "-nP", "-iTCP:"+port, "-sTCP:LISTEN")
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, false
	}
	if err != nil {
		if lsofExitIsNoMatch(err) {
			return nil, true
		}
		return nil, false
	}
	return pidsFromPlainPortLsofOutput(string(out), port), true
}

// lsofExitIsNoMatch reports whether err is lsof's "no files matched" exit —
// the one non-zero exit that is a checked, EMPTY listing rather than a failed
// probe.
//
// lsof exits 1 in both cases, so the exit status alone cannot tell them apart.
// What does is stderr: "nothing matched" is exit 1 with EMPTY stderr, while a
// real failure (bad option, permission problem, unreadable /dev/kmem) is exit 1
// with a message on stderr. cmd.Output() captures that into ExitError.Stderr,
// so it is available here without another subprocess. A deadline hit never
// arrives as an ExitError from lsofOutputWithTimeout at all; it is wrapped as
// context.DeadlineExceeded upstream of this call.
func lsofExitIsNoMatch(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	return lsofNoMatch(exitErr.ExitCode(), exitErr.Stderr)
}

// lsofNoMatch is the pure decision behind lsofExitIsNoMatch: only lsof's own
// "no match" exit (status 1) with nothing on stderr is a checked empty
// listing. Any other status with an empty stderr is not lsof reporting an
// empty result but lsof failing to report at all: a process killed by a
// signal outside our deadline (OOM killer, a sandbox reaping children) exits
// with status -1 and an empty stderr, and an ExitError built without a
// ProcessState reports -1 too. Those must read as unknown, not as "nobody
// holds the port", or the port-ownership check disowns a live holder.
func lsofNoMatch(exitCode int, stderr []byte) bool {
	return exitCode == 1 && len(bytes.TrimSpace(stderr)) == 0
}

func pidsFromLsofPIDList(output string) []int {
	var pids []int
	for _, field := range strings.Fields(output) {
		pid, err := strconv.Atoi(field)
		if err == nil && pidAlive(pid) && !slices.Contains(pids, pid) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func pidsFromPlainPortLsofOutput(output, port string) []int {
	portSuffix := ":" + strings.TrimSpace(port)
	var pids []int
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(line, portSuffix) || !strings.Contains(line, "(LISTEN)") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[1])
		if err == nil && pidAlive(pid) && !slices.Contains(pids, pid) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func cwdFromFormattedLsofOutput(output string) (string, bool) {
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "n") {
			path := normalizeLsofReportedPath(strings.TrimPrefix(line, "n"))
			if path != "" {
				return path, true
			}
		}
	}
	return "", false
}

func cwdFromPlainLsofOutput(output string) (string, bool) {
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 9 || fields[3] != "cwd" {
			continue
		}
		path := plainLsofPath(fields)
		if path != "" {
			return path, true
		}
	}
	return "", false
}

func deletedDataInodeTargetsFromFormattedLsofOutput(output string) []string {
	var targets []string
	var currentName string
	currentDeleted := false
	flush := func() {
		if currentName != "" && currentDeleted {
			targets = append(targets, currentName)
		}
		currentName = ""
		currentDeleted = false
	}

	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'f':
			flush()
		case 'k':
			links := strings.TrimSpace(strings.TrimPrefix(line, "k"))
			if links == "0" {
				currentDeleted = true
			}
		case 'n':
			if currentName != "" {
				flush()
			}
			target := strings.TrimSpace(strings.TrimPrefix(line, "n"))
			if strings.Contains(target, " (deleted)") {
				currentDeleted = true
				target = strings.TrimSuffix(target, " (deleted)")
			}
			currentName = normalizeLsofReportedPath(target)
		}
	}
	flush()
	return targets
}

func deletedDataInodeTargetsFromPlainLsofOutput(output string) []string {
	var targets []string
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(line, " (deleted)") {
			continue
		}
		fields := strings.Fields(strings.TrimSuffix(line, " (deleted)"))
		target := plainLsofPath(fields)
		if target != "" {
			targets = append(targets, target)
		}
	}
	return targets
}

func plainLsofPath(fields []string) string {
	if len(fields) < 9 {
		return ""
	}
	return normalizeLsofReportedPath(strings.Join(fields[8:], " "))
}

func normalizeLsofReportedPath(path string) string {
	path = filepath.Clean(strings.TrimSpace(path))
	switch {
	case path == "/private/tmp":
		return "/tmp"
	case strings.HasPrefix(path, "/private/tmp/"):
		return "/tmp/" + strings.TrimPrefix(path, "/private/tmp/")
	case path == "/private/var":
		return "/var"
	case strings.HasPrefix(path, "/private/var/"):
		return "/var/" + strings.TrimPrefix(path, "/private/var/")
	default:
		return path
	}
}

// processCWDFromLsof reads pid's working directory through lsof, for hosts
// without /proc (darwin).
//
// It keeps the distinction portHolderPIDsFromLsofWithTimeout keeps: lsof's
// own "no match" exit (status 1, empty stderr) is a checked answer that it has
// no cwd to report. That is what lsof gives for an exited pid and for another
// user's process, and neither is this city's managed server, which runs as the
// city's own user; lsofNoCWD returns found=false with a nil error for those.
// Everything else is no answer and is returned as an error, so an ownership
// check reports "cannot tell" instead of "not ours":
//   - a missing lsof, a deadline hit, or any other lsof failure;
//   - output with no cwd record, or a cwd record that is lsof's in-band report
//     of a failed read rather than a path (see usableLsofCWD);
//   - a "no match" for a live pid this user can signal. Such a process is the
//     city user's own, so lsof can read its cwd, and its silence is a failure
//     that -w kept off stderr (darwin lsof prints some per-process read
//     errors only as warnings).
func processCWDFromLsof(pid int) (string, bool, error) {
	return processCWDFromLsofWithTimeout(processCWDLsofTimeout, pid)
}

// processCWDFromLsofWithTimeout is processCWDFromLsof with the lsof deadline
// injectable, so the timeout path can be driven in a test.
func processCWDFromLsofWithTimeout(timeout time.Duration, pid int) (string, bool, error) {
	if _, err := exec.LookPath("lsof"); err != nil {
		return "", false, err
	}
	out, err := lsofOutputWithTimeout(timeout, "-w", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn")
	switch {
	case err == nil:
		if cwd, ok := cwdFromFormattedLsofOutput(string(out)); ok {
			return usableLsofCWD(cwd)
		}
	case errors.Is(err, context.DeadlineExceeded):
		return "", false, err
	case lsofExitIsNoMatch(err):
		return lsofNoCWD(pid)
	}
	out, err = lsofOutputWithTimeout(timeout, "-w", "-a", "-p", strconv.Itoa(pid), "-d", "cwd")
	if err != nil {
		if lsofExitIsNoMatch(err) {
			return lsofNoCWD(pid)
		}
		return "", false, err
	}
	if cwd, ok := cwdFromPlainLsofOutput(string(out)); ok {
		return usableLsofCWD(cwd)
	}
	return "", false, errors.New("lsof listed no cwd record")
}

// usableLsofCWD accepts a cwd lsof reported only when it is a plain absolute
// path. lsof reports a failed cwd read in band, in the NAME field with exit
// status 0: darwin writes "cwd info error: <strerror>" and Linux writes
// "/proc/<pid>/cwd (readlink: <strerror>)". Taking either for a path would
// make a failed read look like a cwd that is not the data dir.
func usableLsofCWD(cwd string) (string, bool, error) {
	if !filepath.IsAbs(cwd) || strings.Contains(cwd, " info error:") || strings.Contains(cwd, " (readlink:") {
		return "", false, fmt.Errorf("lsof reported an unreadable cwd: %q", cwd)
	}
	return cwd, true, nil
}

// lsofNoCWD interprets lsof's "no match" for pid. It is a checked answer for an
// exited pid and for a process this user cannot signal (another user's), and
// a failed read for a live process this user can signal.
//
// Signalable is a slightly wider set than readable: darwin lets a user signal
// a setuid program they started, while lsof cannot read its cwd. Such a
// process reads as undecided, which refuses rather than disowns.
func lsofNoCWD(pid int) (string, bool, error) {
	if pidAlive(pid) && pidSignalableBySelf(pid) {
		return "", false, errors.New("lsof listed no cwd for a live process this user can signal")
	}
	return "", false, nil
}

// pidSignalableBySelf reports whether this process may signal pid: a signal-0
// delivery that succeeds. It fails with a permission error for another user's
// process and for an exited one, and on Windows, where managed Dolt is not
// supported.
func pidSignalableBySelf(pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	defer func() { _ = process.Release() }()
	return process.Signal(syscall.Signal(0)) == nil
}

func benignManagedDeletedInodeTarget(target string) bool {
	clean := filepath.Clean(strings.TrimSpace(target))
	return strings.HasSuffix(clean, string(filepath.Separator)+".dolt"+string(filepath.Separator)+"noms"+string(filepath.Separator)+"LOCK")
}

func processHasDeletedDataInodes(pid int, dataDir string) bool {
	if pid <= 0 {
		return false
	}
	if cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd")); err == nil && strings.HasSuffix(cwd, " (deleted)") {
		return true
	}
	fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err == nil {
		for _, entry := range entries {
			target, readErr := os.Readlink(filepath.Join(fdDir, entry.Name()))
			if readErr != nil || !strings.Contains(target, " (deleted)") {
				continue
			}
			cleanTarget := strings.TrimSuffix(target, " (deleted)")
			if pathWithinOrSame(cleanTarget, dataDir) {
				if benignManagedDeletedInodeTarget(cleanTarget) {
					continue
				}
				return true
			}
		}
		return false
	}
	for _, target := range deletedDataInodeTargetsFromLsof(pid) {
		if pathWithinOrSame(target, dataDir) {
			if benignManagedDeletedInodeTarget(target) {
				continue
			}
			return true
		}
	}
	return false
}

func pathWithinOrSame(path, root string) bool {
	path = normalizePathForCompare(strings.TrimSpace(strings.TrimSuffix(path, " (deleted)")))
	root = normalizePathForCompare(strings.TrimSpace(root))
	if path == "" || root == "" {
		return false
	}
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

func deletedDataInodeTargetsFromLsof(pid int) []string {
	if _, err := exec.LookPath("lsof"); err != nil {
		return nil
	}
	targets := deletedDataInodeTargetsFromFormattedLsof(pid)
	if len(targets) > 0 {
		return targets
	}
	out, err := lsofOutput("-p", strconv.Itoa(pid))
	if err != nil {
		return nil
	}
	return deletedDataInodeTargetsFromPlainLsofOutput(string(out))
}

func deletedDataInodeTargetsFromFormattedLsof(pid int) []string {
	out, err := lsofOutput("-a", "-p", strconv.Itoa(pid), "+L1", "-Fnk")
	if err != nil {
		return nil
	}
	return deletedDataInodeTargetsFromFormattedLsofOutput(string(out))
}

func lsofOutput(args ...string) ([]byte, error) {
	return lsofOutputWithTimeout(lsofCommandTimeout, args...)
}

// lsofOutputWithTimeout runs lsof under the given deadline with the hardening
// every caller needs: a WaitDelay so a child holding the pipes open cannot
// outlive the deadline, and a cancel that kills the whole process group rather
// than the direct child alone.
//
// A deadline hit is reported as an error wrapping context.DeadlineExceeded so
// callers can distinguish a truncated listing from a complete one; whatever lsof
// buffered before the kill is still returned alongside it.
func lsofOutputWithTimeout(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "lsof", args...)
	cmd.WaitDelay = 100 * time.Millisecond
	processgroup.StartCommandInNewGroup(cmd)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Force-kill the whole group, matching the immediate SIGKILL this
		// cancel has always sent: the deadline has passed and a probe holding
		// the output pipes open would otherwise outlive it.
		return processgroup.KillCommandGroup(cmd, 0, processgroup.Options{})
	}
	out, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return out, fmt.Errorf("lsof: %w", ctxErr)
	}
	return out, err
}

func processHasDeletedDataInodesWithin(pid int, dataDir string, timeout time.Duration) bool {
	if processHasDeletedDataInodes(pid, dataDir) {
		return true
	}
	if timeout <= 0 {
		return false
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		if processHasDeletedDataInodes(pid, dataDir) {
			return true
		}
	}
	return false
}

func portHolderPIDsFromProc(port string) ([]int, bool) {
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return nil, true
	}
	inodes, checked := pidutil.ListeningSocketInodes(int(portNum))
	if !checked {
		return nil, false
	}
	if len(inodes) == 0 {
		return nil, true
	}
	pids := processesWithSocketInodes(inodes)
	if len(pids) == 0 {
		// Something IS listening — the LISTEN rows say so — but no readable
		// /proc/<pid>/fd maps to it (typically a holder under another uid).
		// That is not "nobody"; report unknown so callers try lsof or treat
		// it as undetermined, rather than acting on a confident wrong answer.
		return nil, false
	}
	return pids, true
}

// processesWithSocketInodes returns every live process holding one of inodes.
// Unlike pidutil.ListenerPID it does not stop at the first holder: the same
// port number can be bound by several processes (see portHolderPIDs).
func processesWithSocketInodes(inodes map[string]struct{}) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || !pidAlive(pid) {
			continue
		}
		if holds, _ := pidutil.ProcessHoldsSocket(pid, inodes); holds {
			pids = append(pids, pid)
		}
	}
	return pids
}

func managedPIDFromPSByConfig(configFile string) int {
	for _, line := range doltPSLines() {
		if !strings.Contains(line, "dolt sql-server") {
			continue
		}
		if !strings.Contains(line, "--config") || !strings.Contains(line, configFile) {
			continue
		}
		if pid := psLinePID(line); pid > 0 {
			return pid
		}
	}
	return 0
}

func managedPIDFromPSByDataDir(dataDir string) int {
	base := filepath.Base(dataDir)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return 0
	}
	for _, line := range doltPSLines() {
		if !strings.Contains(line, "dolt sql-server") {
			continue
		}
		if !strings.Contains(line, "--data-dir") || !strings.Contains(line, base) {
			continue
		}
		if pid := psLinePID(line); pid > 0 {
			return pid
		}
	}
	return 0
}

func doltPSLines() []string {
	out, err := exec.Command("ps", "ax", "-o", "pid,args").Output()
	if err != nil {
		return nil
	}
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	lines := make([]string, 0, 16)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines
}

func psLinePID(line string) int {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) == 0 {
		return 0
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || !pidAlive(pid) {
		return 0
	}
	return pid
}

func inspectManagedDoltOwnership(pid int, layout managedDoltRuntimeLayout) (bool, bool, error) {
	if pid <= 0 {
		return false, false, nil
	}

	stateDir := strings.TrimSpace(loadDoltRuntimeStateDataDir(layout.StateFile))
	if stateDir != "" && !samePath(stateDir, layout.DataDir) {
		return false, processHasDeletedDataInodes(pid, layout.DataDir), nil
	}

	// An undecided read is retried within the window like a "not owned" one,
	// so a fast transient failure gets another attempt; the error is returned
	// only if the last attempt is still undecided.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		owned, err := managedDoltProcessOwnedWithStateDir(pid, layout, stateDir)
		deleted := processHasDeletedDataInodes(pid, layout.DataDir)
		alive := pidAlive(pid)
		if err != nil && !alive {
			// The process exited between an undecided read and this check:
			// it is gone, and gone is not ours.
			return false, deleted, nil
		}
		if owned || deleted || !alive || time.Now().After(deadline) {
			return owned, deleted, err
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// managedDoltProcessOwnedWithStateDir reports whether pid is this city's
// managed Dolt server.
//
// A non-nil error means the process is alive and its arguments, or the cwd
// its ownership came down to, could not be read, so ownership is undecided.
// It is returned rather than folded into a false so a caller about to kill
// the process, or about to erase the record of it, can tell the two apart.
func managedDoltProcessOwnedWithStateDir(pid int, layout managedDoltRuntimeLayout, stateDir string) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	if stateDir != "" && !samePath(stateDir, layout.DataDir) {
		return false, nil
	}

	procArgs, err := processArgs(pid)
	if err != nil {
		// A process that exited between the liveness check and this read is
		// simply gone, and reporting it as not-owned is correct.
		if !pidAlive(pid) {
			return false, nil
		}
		return false, fmt.Errorf("%w: reading arguments of live pid %d: %w", errManagedDoltIdentityUnavailable, pid, err)
	}
	switch {
	case managedDoltProcessArgsNameOwnedConfig(procArgs, layout):
		return true, nil
	case hasOtherProcessConfig(procArgs):
		return false, nil
	case processDataDirMatches(procArgs, layout.DataDir):
		return true, nil
	default:
		return processCWDMatchesForOwnership(pid, layout.DataDir)
	}
}

func loadDoltRuntimeStateDataDir(path string) string {
	state, err := readDoltRuntimeStateFile(path)
	if err != nil {
		return ""
	}
	return state.DataDir
}

func processArgs(pid int) (string, error) {
	if args, err := processArgsFromProc(pid); err == nil && args != "" {
		return args, nil
	}
	return processArgsFromPS(pid, processArgsPSTimeout)
}

func processArgsFromProc(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "", err
	}
	args := strings.TrimSpace(strings.ReplaceAll(string(data), "\x00", " "))
	if args == "" {
		return "", fmt.Errorf("empty cmdline for pid %d", pid)
	}
	return args, nil
}

func processArgsFromPS(pid int, timeout time.Duration) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	if timeout <= 0 {
		timeout = processArgsPSTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "args=")
	cmd.WaitDelay = 100 * time.Millisecond
	processgroup.StartCommandInNewGroup(cmd)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Force-kill the whole group, matching the immediate SIGKILL this
		// cancel has always sent: the deadline has passed and a probe holding
		// the output pipes open would otherwise outlive it.
		return processgroup.KillCommandGroup(cmd, 0, processgroup.Options{})
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("ps args for pid %d: %w", pid, ctx.Err())
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// managedDoltProcessArgsNameOwnedConfig reports whether argv names one of
// the config files gc renders for THIS city's managed dolt: the published
// one, or the ADR-0064 delivery window's sibling (vp-9ex9z).
//
// The window arm is load-bearing. The window's nested server is started with
// --config dolt-config.window.yaml, and without this arm the
// hasOtherProcessConfig case classifies it as another project's dolt server,
// at which point stopManagedDoltProcessWithOptions declines to signal it and
// a raised-deadline server is stranded on the managed port — the failure the
// config split exists to prevent, reintroduced from the other side.
func managedDoltProcessArgsNameOwnedConfig(args string, layout managedDoltRuntimeLayout) bool {
	return containsProcessConfig(args, layout.ConfigFile) ||
		containsProcessConfig(args, managedDoltDeliveryWindowConfigFile(layout))
}

func containsProcessConfig(args, configFile string) bool {
	return strings.Contains(args, "--config "+configFile) || strings.Contains(args, "--config="+configFile)
}

func hasOtherProcessConfig(args string) bool {
	return strings.Contains(args, "--config")
}

func processDataDirMatches(args, dataDir string) bool {
	index := strings.Index(args, "--data-dir")
	if index < 0 {
		return false
	}
	value := extractFlagValue(args[index:], "--data-dir")
	if value == "" {
		return false
	}
	return samePath(value, dataDir)
}

func extractFlagValue(args, flag string) string {
	fields := strings.Fields(args)
	for i := 0; i < len(fields); i++ {
		field := fields[i]
		if field == flag {
			if i+1 < len(fields) {
				return strings.TrimSpace(fields[i+1])
			}
			return ""
		}
		prefix := flag + "="
		if strings.HasPrefix(field, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(field, prefix))
		}
	}
	return ""
}

// processCWDFn reads a pid's working directory; tests replace it to make the
// read fail at a chosen point. See processCWD.
var processCWDFn = processCWD

// processCWD reads pid's working directory from /proc, falling back to lsof
// where /proc has no entry. found=false with a nil error is a checked answer
// that there is no cwd to report; an error means the cwd could not be read.
//
// A permission error from /proc for a process this user cannot signal is that
// checked answer: Linux refuses to read another user's cwd link, and another
// user's process is not this city's managed server, which runs as the city's
// own user. For a process this user can signal (one made non-dumpable, or
// denied by a security module) it is a failed read.
//
// This process's own cwd is read directly: it needs no /proc or lsof read,
// which on a loaded darwin host can take seconds or miss its deadline.
func processCWD(pid int) (string, bool, error) {
	if pid == os.Getpid() {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false, err
		}
		return cwd, true, nil
	}
	cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
	switch {
	case err == nil:
		return cwd, true, nil
	case errors.Is(err, fs.ErrPermission):
		if pidAlive(pid) && pidSignalableBySelf(pid) {
			return "", false, err
		}
		return "", false, nil
	}
	return processCWDFromLsof(pid)
}

// processCWDMatchesForOwnership reports whether pid's working directory is
// dataDir.
//
// A non-nil error wraps errManagedDoltIdentityUnavailable: the process is
// alive and its cwd could not be read, so whether it is ours is undecided.
// On darwin the cwd comes from lsof, which a loaded host can starve past its
// deadline; reading that as "not ours" let stop clear the runtime state of a
// live server. A process that exited before or during the read is simply
// gone, and reporting it as not matching is correct.
func processCWDMatchesForOwnership(pid int, dataDir string) (bool, error) {
	cwd, found, err := processCWDFn(pid)
	if err != nil {
		if !pidAlive(pid) {
			return false, nil
		}
		return false, fmt.Errorf("%w: reading cwd of live pid %d: %w", errManagedDoltIdentityUnavailable, pid, err)
	}
	return found && samePath(cwd, dataDir), nil
}

// processCWDMatches is processCWDMatchesForOwnership with an unreadable cwd
// read as no match. Its one caller, the standalone-conflict check, refuses a
// start on a match, so an unreadable cwd there means "no conflict found" and
// the start relies on Dolt's own store lock.
func processCWDMatches(pid int, dataDir string) bool {
	matched, err := processCWDMatchesForOwnership(pid, dataDir)
	return err == nil && matched
}

func doltProcessInspectionFields(info managedDoltProcessInspection) []string {
	return []string{
		fmt.Sprintf("managed_pid\t%d", info.ManagedPID),
		"managed_source\t" + info.ManagedSource,
		fmt.Sprintf("managed_owned\t%t", info.ManagedOwned),
		fmt.Sprintf("managed_deleted_inodes\t%t", info.ManagedDeletedInodes),
		fmt.Sprintf("port_holder_pid\t%d", info.PortHolderPID),
		fmt.Sprintf("port_holder_owned\t%t", info.PortHolderOwned),
		fmt.Sprintf("port_holder_deleted_inodes\t%t", info.PortHolderDeletedInodes),
	}
}
