//go:build !windows

package pidutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// probeSignal sends a signal for Alive's existence probe. It is a seam so tests
// can model a process owned by another user, whose probe answers EPERM.
var probeSignal = syscall.Kill

func platformAlive(pid int) bool {
	probeErr := probeSignal(pid, 0)
	if probeErr != nil && !errors.Is(probeErr, syscall.EPERM) {
		return false
	}
	statPath := filepath.Join("/proc", strconv.Itoa(pid), "stat")
	data, err := readProcStat(statPath)
	if err != nil {
		// With /proc mounted, a missing entry after a successful kill(0)
		// means the process was reaped in between. The ps zombie probe
		// below finds nothing for a vanished PID and would report it alive.
		// After EPERM the process exists: its entry can be hidden (hidepid)
		// rather than gone, so that case keeps the ps probe.
		if probeErr == nil && errors.Is(err, fs.ErrNotExist) && procMounted() {
			return false
		}
		// Without /proc (darwin), ask the kernel process record before the
		// fail-open ps probe.
		if dead, known := procStateDead(pid); known {
			return !dead
		}
		return !psReportsZombie(pid)
	}
	state, ok := procStatState(string(data))
	if ok && state == "Z" {
		return false
	}
	return true
}

// procMounted reports whether this host serves process state through /proc,
// so a missing /proc/<pid> entry is authoritative.
func procMounted() bool {
	_, err := os.Stat("/proc/self/stat")
	return err == nil
}

// platformStartTime answers StartTime where /proc could not: darwin's kernel
// process record first, then ps. Each token carries its mechanism's tag (see
// sameStartIdentity).
func platformStartTime(pid int) (string, error) {
	if token, ok := procStartTime(pid); ok {
		return startTimeMechSysctl + ":" + token, nil
	}
	token, psErr := psStartTime(pid)
	if psErr != nil {
		return "", psErr
	}
	return startTimeMechPS + ":" + token, nil
}

// platformChildPIDs answers ChildPIDs where /proc could not: the darwin kernel
// process table first, then ps.
func platformChildPIDs(parent int) ([]int, error) {
	if children, ok := sysctlChildPIDs(parent); ok {
		return children, nil
	}
	return psChildPIDs(parent)
}

// platformCmdline answers Cmdline where /proc could not: kern.procargs2 on
// darwin first, then ps.
func platformCmdline(pid int) ([]string, error) {
	if argv, ok := procCmdline(pid); ok {
		return argv, nil
	}
	return psCmdline(pid)
}
