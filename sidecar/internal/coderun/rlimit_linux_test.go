//go:build linux && !race

package coderun

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Single-step builtins reach gigabytes without passing the operator cap; the
// child's rlimit is what stops them (ADR-0090 §4). The run must end with a
// "memory limit" error and leave the parent small.
func TestRlimitStopsSingleStepAllocations(t *testing.T) {
	big := "l = ['x' * (1 << 24)] * 300\n" // 300 references to one 16 MB string
	for name, src := range map[string]string{
		"join":         big + "s = ''.join(l)",
		"str":          big + "s = str(l)",
		"print":        big + "print(l)",
		"json_encode":  big + "s = json_encode(l)",
		"result":       big + "result = l",
		"range":        "l = list(range(1 << 27))",
		"replace":      "s = ('a' * (1 << 23)).replace('a', 'b' * 1000)",
		"format":       "x = 'a' * 1000\nfor i in range(40):\n    x = '%s%s' % (x, x)",
		"join-doubled": "x = ['a' * (1 << 23)] * 20\ny = ''.join(x + x + x)\nz = [y] * 40\nw = ''.join(z)",
	} {
		start := time.Now()
		out, isErr := runS(t, src)
		if !isErr || !strings.Contains(out, "memory limit") {
			t.Errorf("%s: got %.300q", name, out)
		}
		t.Logf("%s: stopped in %v", name, time.Since(start).Round(time.Millisecond))
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.Sys > 200<<20 {
		t.Errorf("the parent holds %d MB", ms.Sys>>20)
	}
}

func TestRlimitStillRunsNormalWork(t *testing.T) {
	out, isErr := runS(t, "t = 0\nfor i in range(100000):\n    t += i * i\nresult = t\n")
	if isErr || !strings.Contains(out, "result = 333328333350000") {
		t.Fatal(out)
	}
}

// Logs what one run costs: wall time from Run to answer, and the child's peak RSS.
func TestChildOverhead(t *testing.T) {
	const n = 20
	start := time.Now()
	for range n {
		runS(t, "result = 1")
	}
	t.Logf("trivial run: %v each", (time.Since(start) / n).Round(time.Millisecond))

	exe, _ := os.Executable()
	cmd := exec.Command(exe, ChildArg, "134217728")
	cmd.Env = childEnv(DefaultChildCap)
	in, _ := cmd.StdinPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writeMsg(in, msg{T: "init", Src: "result = 1"})
	_ = cmd.Wait()
	t.Logf("child peak RSS (trivial): %d KB", cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss)
	cmd = exec.Command(exe, ChildArg, "134217728")
	cmd.Env = childEnv(DefaultChildCap)
	in, _ = cmd.StdinPipe()
	_ = cmd.Start()
	_ = writeMsg(in, msg{T: "init", Src: "l = [i for i in range(200000)]\nresult = len(l)"})
	_ = cmd.Wait()
	t.Logf("child peak RSS (200k-element list): %d KB", cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss)
}
