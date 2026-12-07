package mcpserver

import (
	"os"
	"testing"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

// run_code re-executes the test binary as its child.
func TestMain(m *testing.M) {
	coderun.MaybeChild()
	os.Exit(m.Run())
}
