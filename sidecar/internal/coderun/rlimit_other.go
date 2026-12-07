//go:build !linux || race

package coderun

// limitMemory is a no-op where RLIMIT_DATA is not enforced (macOS) and under
// the race detector, whose shadow memory would trip it. The sidecar ships
// Linux without -race.
func limitMemory(int64) {}
