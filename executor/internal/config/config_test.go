package config

import "testing"

func getenv(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

// TestLoadExecutor: each field comes from its own variable; the ports default when unset (or blank: getenv cannot tell), the token is read raw.
func TestLoadExecutor(t *testing.T) {
	if c := LoadExecutor(getenv(map[string]string{"GRPC_PORT": "1", "HTTP_PORT": "2", "THOT_AUTH_TOKEN": " tok ", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://otel:4318/v1/traces"})); c != (Executor{GRPCPort: "1", HTTPPort: "2", AuthToken: " tok ", TracesEndpoint: "http://otel:4318/v1/traces"}) {
		t.Errorf("set: %+v", c)
	}
	// Through getenv a blank variable and an unset one are the same "", so there is one case.
	if c := LoadExecutor(getenv(nil)); c != (Executor{GRPCPort: "9090", HTTPPort: "8080"}) {
		t.Errorf("unset: %+v", c)
	}
}

// The FromProcess calls are Load over the real environment.
func TestFromProcess(t *testing.T) {
	t.Setenv("GRPC_PORT", "7")
	if c := ExecutorFromProcess(); c.GRPCPort != "7" {
		t.Errorf("%+v", c)
	}
}
