//go:build windows

package runtime

import "testing"

// Windows writes a well-known account's SID as its SDDL alias when it renders
// a security descriptor back to SDDL, which is how the private-path checks read
// a DACL (handleDACLString). The owner-only DACL they expect must take the same
// form, or a private directory created by such an account fails its own check:
// LocalSystem for a service, or the built-in Administrator (RID 500, rendered
// LA) that runs GitHub's hosted Windows runners.
func TestRenderedOwnerOnlyDACLWritesWellKnownSIDsAsTheirAlias(t *testing.T) {
	for _, tc := range []struct {
		sid       string
		directory bool
		want      string
	}{
		{sid: "S-1-5-18", directory: true, want: "D:P(A;OICI;FA;;;SY)"},
		{sid: "S-1-5-18", directory: false, want: "D:P(A;;FA;;;SY)"},
		{sid: "S-1-5-32-544", directory: true, want: "D:P(A;OICI;FA;;;BA)"},
	} {
		got, err := renderedOwnerOnlyDACL(tc.sid, tc.directory)
		if err != nil {
			t.Fatalf("renderedOwnerOnlyDACL(%q, %v): %v", tc.sid, tc.directory, err)
		}
		if got != tc.want {
			t.Errorf("renderedOwnerOnlyDACL(%q, %v) = %q, want %q", tc.sid, tc.directory, got, tc.want)
		}
	}
}
