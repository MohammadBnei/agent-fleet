package main

import (
	"net/http"
	"sync/atomic"
	"time"
)

// drainDelay is how long core keeps serving after SIGTERM. The Service drops a
// terminating pod from its endpoints a second or two after the signal; until
// then a request can still arrive, and a closed listener would refuse it.
// Under terminationGracePeriodSeconds (30) with the 10 s Shutdown after it.
const drainDelay = 5 * time.Second

// healthz is the kubelet probe: 200 while serving, 503 once draining, so the
// pod leaves readiness while it still answers what is already on its way.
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
