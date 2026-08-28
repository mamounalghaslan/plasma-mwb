// cmd/mwbd/fake.go
package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

// runFake cycles through representative states so the applet can be developed
// without a Windows peer or uinput access.
func runFake(ctx context.Context, store *state.Store) {
	steps := []func(*state.Snapshot){
		func(s *state.Snapshot) {
			s.Phase = state.Connecting
			s.Host = "192.168.1.100"
			s.MachineName = "linux"
			s.Configured = true
			s.LastError = ""
		},
		func(s *state.Snapshot) {
			s.Phase = state.Connected
			s.RemoteName = "DESKTOP-FAKE"
			s.ConnectedSince = time.Now().Unix()
		},
		func(s *state.Snapshot) { s.HasFocus = true },
		func(s *state.Snapshot) { s.HasFocus = false },
		func(s *state.Snapshot) {
			s.Phase = state.Errored
			s.LastError = "connection reset by peer"
			s.RemoteName = ""
			s.ConnectedSince = 0
		},
		func(s *state.Snapshot) {
			s.Phase = state.Disconnected
			s.LastError = ""
		},
	}

	slog.Info("fake mode: cycling synthetic state every 3s")
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			store.Update(steps[i%len(steps)])
		}
	}
}
