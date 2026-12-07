//go:build linux && !race

package coderun

import "syscall"

// limitMemory caps the child's private writable memory. RLIMIT_DATA, not
// RLIMIT_AS: Go reserves address space it never touches, which AS would count.
func limitMemory() {
	_ = syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: ChildMemLimit, Max: ChildMemLimit})
}
