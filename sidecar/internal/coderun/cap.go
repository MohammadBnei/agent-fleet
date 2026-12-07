package coderun

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The child's memory cap is derived from the container's cgroup, because the
// sidecar container is small (512Mi, 256Mi on a Guaranteed pod) and shared with
// the parent: cap = min(DefaultChildCap, room left - childHeadroom), and a run
// is refused below minChildCap.
const (
	DefaultChildCap = 128 << 20
	minChildCap     = 32 << 20
	childHeadroom   = 64 << 20
)

// cgroupDir is where cgroup v2 memory files are read; a test points it elsewhere.
var cgroupDir = "/sys/fs/cgroup"

func childCap(dir string) (int64, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		return DefaultChildCap, nil // no cgroup v2 (macOS, tests)
	}
	limit := strings.TrimSpace(string(raw))
	if limit == "max" {
		return DefaultChildCap, nil
	}
	max, err := strconv.ParseInt(limit, 10, 64)
	if err != nil {
		return DefaultChildCap, nil
	}
	var cur int64
	if raw, err := os.ReadFile(filepath.Join(dir, "memory.current")); err == nil {
		cur, _ = strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	}
	c := min(int64(DefaultChildCap), max-cur-childHeadroom)
	if c < minChildCap {
		return 0, fmt.Errorf("not enough memory left in the sidecar container to run a script (%d MB free, %d MB needed with headroom)", (max-cur)>>20, (minChildCap+childHeadroom)>>20)
	}
	return c, nil
}
