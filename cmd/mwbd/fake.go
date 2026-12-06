// cmd/mwbd/fake.go
package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/capture"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

// fakeCaptureErrors are the failures reverse control can report. The timeline
// shows one per lap, so every action hint in the applet gets seen.
var fakeCaptureErrors = []string{
	captureDeniedMsg,
	captureNoEdgePrefix + "DESKTOP-FAKE; set control_edge",
	capturePortalMissingMsg,
	captureFailure("place the barrier", fmt.Errorf("%w: 2 outputs reach the right edge", capture.ErrNoOuterEdge)),
	captureLostMsg,
}

// fakeTimeline is one lap of synthetic state: connected, the three
// directions in turn, a reverse-control error, then back to local and a
// dropped connection.
func fakeTimeline() []func(*state.Snapshot) {
	lap := 0
	return []func(*state.Snapshot){
		func(s *state.Snapshot) {
			s.Phase = state.Connecting
			s.Host = "192.168.1.100"
			s.MachineName = "linux"
			s.Configured = true
			s.LastError = ""
			s.Direction = state.DirectionLocal
		},
		func(s *state.Snapshot) {
			s.Phase = state.Connected
			s.RemoteName = "DESKTOP-FAKE"
			s.ConnectedSince = time.Now().Unix()
		},
		func(s *state.Snapshot) {
			s.Direction = state.DirectionRemoteHere
			s.KeepingAwake = true
		},
		func(s *state.Snapshot) {
			s.Direction = state.DirectionLocal
			s.KeepingAwake = false
		},
		func(s *state.Snapshot) { s.Direction = state.DirectionHereRemote },
		func(s *state.Snapshot) {
			s.Direction = state.DirectionLocal
			s.LastError = fakeCaptureErrors[lap%len(fakeCaptureErrors)]
			lap++
		},
		func(s *state.Snapshot) { s.LastError = "" },
		func(s *state.Snapshot) {
			s.Phase = state.Errored
			s.LastError = "connection reset by peer"
			s.RemoteName = ""
			s.ConnectedSince = 0
			s.Direction = state.DirectionLocal
		},
		func(s *state.Snapshot) {
			s.Phase = state.Disconnected
			s.LastError = ""
		},
	}
}

// runFake cycles through representative states so the applet can be developed
// without a Windows peer or uinput access.
func runFake(ctx context.Context, store *state.Store) {
	steps := fakeTimeline()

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
