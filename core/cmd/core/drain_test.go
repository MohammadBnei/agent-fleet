package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func probe(h http.HandlerFunc) int {
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	return rec.Code
}

func TestHealthzFlipsTo503WhileDraining(t *testing.T) {
	var d atomic.Bool
	h := healthz(&d)
	if got := probe(h); got != http.StatusOK {
		t.Fatalf("before drain: %d, want 200", got)
	}
	done := make(chan struct{})
	go func() { drain(&d, 100*time.Millisecond); close(done) }()
	time.Sleep(30 * time.Millisecond)
	if got := probe(h); got != http.StatusServiceUnavailable {
		t.Fatalf("during drain: %d, want 503", got)
	}
	select {
	case <-done:
		t.Fatal("drain returned before its delay")
	default:
	}
	<-done
	if got := probe(h); got != http.StatusServiceUnavailable {
		t.Fatalf("after drain: %d, want 503", got)
	}
}
