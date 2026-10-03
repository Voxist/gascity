package beadmeta

import "testing"

func TestIsTruthy(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{" yes ", true},
		{"Yes", true},
		{"", false},
		{"0", false},
		{"false", false},
		{"no", false},
		{"2", false},
		{"on", false},
	} {
		if got := IsTruthy(tc.value); got != tc.want {
			t.Errorf("IsTruthy(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// TestIsParkedNamesOnlyExplicitHolds pins the park predicate to the two holds
// Gas City already treats as "waiting on a person". gc.awaiting_human is
// session-scoped and must not park a bead on its own.
func TestIsParkedNamesOnlyExplicitHolds(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		md     map[string]string
		want   bool
	}{
		{name: "empty", want: false},
		{name: "human label", labels: []string{"human"}, want: true},
		{name: "human label padded", labels: []string{" human "}, want: true},
		{name: "capitalised label", labels: []string{"Human"}, want: false},
		{name: "prefixed label", labels: []string{"mpr-human-hold"}, want: false},
		{name: "do_not_auto_route 1", md: map[string]string{DoNotAutoRouteMetadataKey: "1"}, want: true},
		{name: "do_not_auto_route true", md: map[string]string{DoNotAutoRouteMetadataKey: "true"}, want: true},
		{name: "do_not_auto_route yes", md: map[string]string{DoNotAutoRouteMetadataKey: "yes"}, want: true},
		{name: "do_not_auto_route 0", md: map[string]string{DoNotAutoRouteMetadataKey: "0"}, want: false},
		{name: "awaiting_human alone", md: map[string]string{AwaitingHumanMetadataKey: "sess-dead"}, want: false},
		{name: "unrelated", labels: []string{"hold:mayor"}, md: map[string]string{RunTargetMetadataKey: "pool"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsParked(tc.labels, tc.md); got != tc.want {
				t.Fatalf("IsParked(%v, %v) = %v, want %v", tc.labels, tc.md, got, tc.want)
			}
		})
	}
}
