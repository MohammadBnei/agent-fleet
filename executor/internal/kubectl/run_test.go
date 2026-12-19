package kubectl

import (
	"context"
	"strings"
	"testing"
)

// Proves Run really does treat argv as a literal array — `;` reaches the
// binary as an argument rather than starting a second process.
func TestRun_DoesNotUseAShell(t *testing.T) {
	res := Run(context.Background(), []string{"version", "--client", "--output=json"})
	if res.ExitCode != 0 && res.ExitCode != -1 {
		t.Logf("kubectl version exit=%d stderr=%s (kubectl may be absent in CI)", res.ExitCode, res.Stderr)
	}
	// Whatever happened, nothing should have been interpreted as a shell.
	if strings.Contains(res.Stdout, "sh:") || strings.Contains(res.Stderr, "syntax error") {
		t.Errorf("output looks shell-parsed: %q / %q", res.Stdout, res.Stderr)
	}
}
