package beadmeta

import "strings"

// IsTruthy reports whether a metadata value reads as an enabled flag: "1",
// "true" or "yes", case-insensitive and trimmed. bd type-infers
// `--set-metadata key=1` to a JSON integer and `key=true` to a JSON boolean,
// and the beads StringMap decode coerces both to their string form, so a flag
// reader must accept every decoded spelling rather than compare to "1".
func IsTruthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// IsParked reports whether a bead carries an explicit hold that tells route
// recovery to leave its empty gc.routed_to alone: the human label
// (HasHumanLabel) or a truthy gc.do_not_auto_route (IsTruthy). Both name a
// bead waiting on a person, so its cleared route is deliberate, not lost.
// Canonical dispatch holds (HasDispatchHold) are a separate check.
//
// gc.awaiting_human is not a park: it names the asking seat's session and
// means something only while that seat holds the claim, and releasing the
// claim does not clear it.
func IsParked(labels []string, metadata map[string]string) bool {
	return HasHumanLabel(labels) || IsTruthy(metadata[DoNotAutoRouteMetadataKey])
}
