package grpcserver

import "testing"

// The baked FLEET_VERSION (provisioner/Dockerfile) names the definitions ref only for a release or a
// default-branch build after one.
func TestReleaseRef(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"8.11.2", "8.11.2", true},
		{"8.11.2+abcdef123456", "8.11.2", true},
		{"8.11.2-dev+abcdef123456", "", false},
		{"0.0.0+abcdef123456", "", false},
		{"dev", "", false},
		{"", "", false},
	} {
		got, ok := releaseRef(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("releaseRef(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
