//go:build live

// Smoke test of the real keep-awake watchers against the desktop this runs on.
// Run: go test -tags live -run TestLive -v ./cmd/mwbd
package main

import (
	"context"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/idle"
)

func TestLiveScreenLock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan bool)
	errc := make(chan error, 1)
	go func() { errc <- watchScreenLock(ctx, out) }()
	select {
	case v := <-out:
		t.Logf("screen locked = %v", v)
	case err := <-errc:
		t.Fatalf("watchScreenLock returned %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("no lock state in 3s")
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("watchScreenLock after cancel = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watchScreenLock did not exit on cancel")
	}
}

func TestLiveIdle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan idle.Event)
	errc := make(chan error, 1)
	go func() { errc <- realAwakeDeps().watchIdle(ctx, out) }()
	select {
	case ev := <-out:
		t.Logf("first event = %v at %v", ev.Kind, ev.At)
		if ev.Kind != idle.Started {
			t.Errorf("first event = %v, want Started", ev.Kind)
		}
	case err := <-errc:
		t.Fatalf("watchIdle returned %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("no event in 3s")
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("watchIdle after cancel = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watchIdle did not exit on cancel")
	}
}
