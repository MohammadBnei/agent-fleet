// Package config is the configuration of the executor's binaries,
// thot-executor and the remediation executor: one struct each, read from the
// environment once (ExecutorFromProcess) or from a test's map (LoadExecutor). Nothing else in this module reads the environment
// (TestEnvBan; mountain plan/15 §5), apart from the child-process pass-through
// that test names.
package config

import "os"

// Executor is what thot-executor runs with. Each field names its variable; a
// blank variable is an unset one except where a field says otherwise.
//
// It reports no problems of its own: the one rule, the bearer token's length,
// is newGRPCServer's (cmd/executor), which the tests call and which is twinned
// with the provisioner's, so the refusal is made where the server is built and
// the shipped wiring is the tested wiring.
type Executor struct {
	// GRPCPort is the ExecutorService listener's port (GRPC_PORT, default
	// "9090"). A string, as the listener wants it: a value that is no port
	// fails at Listen.
	GRPCPort string
	// HTTPPort is the liveness listener's port (HTTP_PORT, default "8080").
	HTTPPort string
	// AuthToken is the bearer every call must present (THOT_AUTH_TOKEN, read
	// raw). Empty, blank or short refuses to start.
	AuthToken string
	// TracesEndpoint is the OTLP/HTTP traces URL, /v1/traces included
	// (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, read raw). Empty exports nothing;
	// a malformed one refuses the start, in cmd/executor where telemetry.New
	// checks it.
	TracesEndpoint string
}

// ExecutorFromProcess is thot-executor's configuration from its environment:
// the one call that reads it.
func ExecutorFromProcess() Executor { return LoadExecutor(os.Getenv) }

// LoadExecutor is thot-executor's configuration from getenv.
func LoadExecutor(getenv func(string) string) Executor {
	port := func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}
	return Executor{
		GRPCPort:       port("GRPC_PORT", "9090"),
		HTTPPort:       port("HTTP_PORT", "8080"),
		AuthToken:      getenv("THOT_AUTH_TOKEN"),
		TracesEndpoint: getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"),
	}
}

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
