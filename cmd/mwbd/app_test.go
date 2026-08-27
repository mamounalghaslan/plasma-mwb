// cmd/mwbd/app_test.go
package main

import (
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

// TestDisconnectClearsErrorState locks in finding 2: a user-initiated
// Disconnect must not leave a stale LastError (or any other connected-state
// field) behind, even though closing the connection makes ReceiveLoop return
// a "use of closed network connection" error that connectLoop would
// otherwise be tempted to publish.
func TestDisconnectClearsErrorState(t *testing.T) {
	store := state.NewStore()
	a := newApp("", nil, store)

	store.Update(func(s *state.Snapshot) {
		s.Phase = state.Connected
		s.RemoteName = "DESKTOP-OLD"
		s.ConnectedSince = 12345
		s.HasFocus = true
		s.LastError = "some stale error"
	})

	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect() returned error: %v", err)
	}

	snap := store.Get()
	if snap.Phase != state.Disconnected {
		t.Errorf("Phase = %q, want %q", snap.Phase, state.Disconnected)
	}
	if snap.LastError != "" {
		t.Errorf("LastError = %q, want empty", snap.LastError)
	}
	if snap.RemoteName != "" {
		t.Errorf("RemoteName = %q, want empty", snap.RemoteName)
	}
	if snap.ConnectedSince != 0 {
		t.Errorf("ConnectedSince = %d, want 0", snap.ConnectedSince)
	}
	if snap.HasFocus {
		t.Errorf("HasFocus = true, want false")
	}
}

// TestDisconnectNilConn asserts Disconnect is safe to call when there is no
// live connection (a.conn is nil) — the common case, e.g. before any
// connection has ever been made.
func TestDisconnectNilConn(t *testing.T) {
	store := state.NewStore()
	a := newApp("", nil, store)

	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect() with nil conn returned error: %v", err)
	}

	snap := store.Get()
	if snap.Phase != state.Disconnected {
		t.Errorf("Phase = %q, want %q", snap.Phase, state.Disconnected)
	}
}
