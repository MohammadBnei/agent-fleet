package main

import (
	"net/http"
	"sync/atomic"
	"time"
)

// drainDelay is how long the provisioner keeps serving after SIGTERM: the
// Service drops a terminating pod from its endpoints a second or two later,
// and a closed listener would refuse a call routed before that.
const drainDelay = 5 * time.Second

// healthz answers 200 while serving and 503 once draining.
func healthz(draining *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if draining.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

// drain flips /healthz to 503 and waits d. Every server stays up meanwhile.
func drain(draining *atomic.Bool, d time.Duration) {
	draining.Store(true)
	time.Sleep(d)
}
