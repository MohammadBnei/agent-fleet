// Package config is the configuration of the remediation executor: one struct,
// read from the environment once (RemediationFromProcess) or from a test's map
// (LoadRemediation). Nothing else in this module reads the environment
// (TestEnvBan; mountain plan/15 §5), apart from the child-process pass-through
// that test names.
package config

import "os"

// Remediation is what the remediation executor runs with (ADR-0086 §3): the
// id of the one approved row to run.
type Remediation struct {
	// ID is the remediations row to pull (REMEDIATION_ID, required).
	ID string
}

// RemediationFromProcess is the remediation executor's configuration from its
// environment: the one call that reads it.
func RemediationFromProcess() Remediation { return LoadRemediation(os.Getenv) }

// LoadRemediation is the remediation executor's configuration from getenv.
func LoadRemediation(getenv func(string) string) Remediation {
	return Remediation{ID: getenv("REMEDIATION_ID")}
}
