//go:build linux && !race

package coderun

import "syscall"

// limitMemory caps the child's private writable memory. RLIMIT_DATA, not
// RLIMIT_AS: Go reserves address space it never touches, which AS would count.
func limitMemory(memCap int64) {
	_ = syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: uint64(memCap), Max: uint64(memCap)})
}
