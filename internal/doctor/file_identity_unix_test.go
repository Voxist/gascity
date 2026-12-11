//go:build !windows

package doctor

import "testing"

// TestStatFieldToUint64 pins the contract that an unrecognized field type is
// reported as unavailable rather than as zero. A zero device on the disk side
// against a real one from lsof would read as a divergence on a healthy host.
func TestStatFieldToUint64(t *testing.T) {
	for name, tc := range map[string]struct {
		in     any
		want   uint64
		wantOK bool
	}{
		"uint64":            {uint64(42), 42, true},
		"int64":             {int64(42), 42, true},
		"uint32":            {uint32(42), 42, true},
		"int32":             {int32(42), 42, true},
		"negative int32":    {int32(-1), 0xffffffff, true},
		"unknown type":      {"not a number", 0, false},
		"unknown int width": {int16(42), 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := statFieldToUint64(tc.in)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if got != tc.want {
				t.Errorf("value = %d, want %d", got, tc.want)
			}
		})
	}
}
