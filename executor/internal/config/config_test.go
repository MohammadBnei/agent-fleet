package config

import "testing"

// The FromProcess call is Load over the real environment.
func TestFromProcess(t *testing.T) {
	t.Setenv("REMEDIATION_ID", "r2")
	if c := RemediationFromProcess(); c.ID != "r2" {
		t.Errorf("%+v", c)
	}
}
