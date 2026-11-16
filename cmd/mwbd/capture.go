// cmd/mwbd/capture.go
//
// The capture runner owns the InputCapture session that lets this machine
// drive the peer (control_windows). This file holds its lifecycle: when a
// session may exist, and how it is started and stopped. capture_session.go
// holds what one session does: open, arm, pump, re-arm, tear down.
//
// Lifecycle:
//
//	connected (after adopt)      -> start a session goroutine, if control_windows
//	                                is on and consent was not refused
//	  session: edge (control_edge, else the peer's layout, else LastError and
//	           keep listening) -> Open (consent dialog) -> persist token ->
//	           Zones, SetBarriers, EISFD, ei dial, install into the Machine,
//	           Enable, OnArmed -> pump
//	  pump:    ei events and portal signals -> Machine, inside Handler.Do;
//	           ZonesChanged / display change / layout change -> re-arm;
//	           Disabled while idle -> Enable again after a back-off;
//	           ei or portal gone -> tear down (the pointer comes home), set
//	           LastError, rebuild after a back-off; a failed rebuild is
//	           retried with a growing back-off, except a consent refusal
//	shutdown (root ctx)          -> stop as below while the connection is still
//	                                up, then ByeBye, then close the socket
//	disconnected                 -> stop: drain queued signals and events into
//	                                the Machine, OnPeerLost, detach, Close
//	SetControlWindows(false)     -> stop: drain, SetCaptureEnabled(false),
//	                                detach, Close
//	SetControlWindows(true)      -> SetCaptureEnabled(true) on a real change;
//	                                start a session if connected and none runs
//
// Direction publishing goes through Handler.OnDirection only (set in run);
// Machine.OnChange is deliberately left nil so each transition is published
// exactly once.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	godbus "github.com/godbus/dbus/v5"

	"github.com/mamounalghaslan/plasma-mwb/internal/capture"
	"github.com/mamounalghaslan/plasma-mwb/internal/capture/ei"
	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/network"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

const (
	// captureBarrierID is the one barrier the daemon places.
	captureBarrierID = 1
	// captureEdgeWait is how long after the handshake the runner waits for
	// the peer's machine layout before saying it cannot pick an edge. MWB
	// broadcasts the layout right after the handshake.
	captureEdgeWait = 5 * time.Second
	// captureCallTimeout bounds one portal call. The calls the Machine makes
	// (Release, Enable, Disable) get a fresh context each, so a cancelled
	// session context can never skip the Release that puts the pointer back.
	captureCallTimeout = 5 * time.Second
	// captureRetryBase and captureRetryMax shape the back-off for re-enabling
	// a session the portal disabled and for rebuilding a dead one. The first
	// starts over after a successful arm; the rebuild back-off only once the
	// session has proved healthy (see captureStableWait).
	captureRetryBase = time.Second
	captureRetryMax  = 30 * time.Second
	// captureStableWait is how long an armed session must stay up, without
	// capturing the pointer, before it counts as healthy and the rebuild
	// back-off starts over. Arming alone is not enough: a session that arms
	// and dies at once would otherwise be rebuilt every second, and without
	// a remembered restore token every rebuild pops the consent dialog.
	captureStableWait = 10 * time.Second
	// captureShutdownWait bounds how long shutdown waits for the capture
	// teardown before it says ByeBye and closes the socket anyway. The
	// teardown needs the handler's lock, and a ReceiveLoop stuck in a send
	// holds it until the socket is closed.
	captureShutdownWait = 3 * time.Second

	// The LastError messages the applet gives a hint for. It matches them
	// exactly, or by these prefixes, so keep FullRepresentation.qml in step.
	captureDeniedMsg        = "capture: permission denied in the portal dialog"
	capturePortalMissingMsg = "capture: input capture portal not available (Plasma 6.1+ on Wayland)"
	captureNoEdgePrefix     = "capture: cannot tell which edge leads to "
	captureSharedEdgePrefix = "capture: place the barrier: edge is shared with another output"

	// captureLostMsg stands while a session that died is being rebuilt.
	captureLostMsg = "capture: the input capture session ended; opening a new one"
)

// captureDeps is the seam between the runner and the real portal, ei stack
// and clock. Tests substitute all of them: opening the real portal pops a
// consent dialog on the desktop.
type captureDeps struct {
	probeDeps
	// after is time.After.
	after func(time.Duration) <-chan time.Time
	// edgeWait is how long to wait for the layout; see captureEdgeWait.
	edgeWait time.Duration
	// stableWait is the session stability window; see captureStableWait.
	stableWait time.Duration
}

// realCaptureDeps wires the real InputCapture portal and ei client. It is
// deliberately not unit-tested.
func realCaptureDeps() captureDeps {
	return captureDeps{
		probeDeps:  probeDeps{open: openPortalSession, dialEI: dialEIStream("mwbd")},
		after:      time.After,
		edgeWait:   captureEdgeWait,
		stableWait: captureStableWait,
	}
}

// openPortalSession opens a capture session on a private session-bus
// connection, so a portal that misbehaves cannot disturb the daemon's exported
// D-Bus service, and the connection ends with the session.
func openPortalSession(ctx context.Context, token string) (capture.Session, error) {
	bus, err := godbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("connect to session bus: %w", err)
	}
	sess, err := capture.Open(ctx, bus, capture.Options{RestoreToken: token, ClientName: "mwbd"})
	if err != nil {
		_ = bus.Close()
		return nil, err
	}
	return &busSession{Session: sess, bus: bus}, nil
}

// busSession closes its private bus connection after the session.
type busSession struct {
	capture.Session
	bus *godbus.Conn
}

func (s *busSession) Close() error {
	err := s.Session.Close()
	_ = s.bus.Close()
	return err
}

// dialEIStream returns a probeDeps.dialEI that connects to the ei socket fd,
// runs the receive loop, and returns its events plus a teardown function.
func dialEIStream(name string) func(ctx context.Context, fd int) (<-chan ei.Event, func() error, error) {
	return func(ctx context.Context, fd int) (<-chan ei.Event, func() error, error) {
		dctx, cancelDial := context.WithTimeout(ctx, captureCallTimeout)
		client, err := ei.DialContext(dctx, fd, name)
		cancelDial()
		if err != nil {
			return nil, nil, err
		}
		runCtx, cancel := context.WithCancel(ctx)
		events := client.Run(runCtx)
		return events, func() error {
			cancel()
			return client.Close()
		}, nil
	}
}

// captureSettings is what the runner reads from the config.
type captureSettings struct {
	token string // capture_restore_token
	edge  string // control_edge; "" derives it from the layout
	// peerAspect is windows_screen as width/height; 0 assumes 16:9.
	peerAspect float64
}

// capturePeer is the live connection a session drives.
type capturePeer struct {
	conn     network.PeerConn
	local    string // our name as handshaken, which the layout uses
	remote   string // the peer's name
	remoteID uint32 // the peer's machine id, the Des of everything we send
}

// stopReason says why a session is being stopped from outside.
type stopReason int

const (
	stopPeerLost  stopReason = iota // disconnect or shutdown
	stopToggleOff                   // SetControlWindows(false)
)

// captureSession is the handle on one running session goroutine.
type captureSession struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu sync.Mutex
	// reason is set before cancel, read by the goroutine's teardown.
	reason stopReason
	// toggledOff records that the teardown ran SetCaptureEnabled(false), so
	// setEnabled does not run it a second time.
	toggledOff bool
}

func (cs *captureSession) stopReason() stopReason {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.reason
}

func (cs *captureSession) finished() bool {
	select {
	case <-cs.done:
		return true
	default:
		return false
	}
}

// captureRunner keeps a capture session alive while control_windows is on
// and a peer is connected.
//
// Every Machine call and every write to the Machine's fields happens inside
// h.Do, serialised with packet handling (see network.Handler).
type captureRunner struct {
	ctx       context.Context // the daemon's root context
	h         *network.Handler
	m         *network.Machine
	store     *state.Store
	deps      captureDeps
	settings  func() captureSettings
	saveToken func(string) error

	// opMu serialises connected, disconnected and setEnabled, including the
	// wait for a stopping session, so a new session can never be installed
	// while the previous one is still being torn down.
	opMu sync.Mutex

	// mu guards the fields below.
	mu      sync.Mutex
	enabled bool
	denied  bool // consent refused; no Open until the toggle is set again
	closed  bool // the daemon is shutting down; no new sessions
	peer    *capturePeer
	cur     *captureSession

	// matrix and remap wake the session goroutine: a new peer layout, or a
	// display change seen by watchDisplays. Buffered so a wake-up is never
	// lost and never blocks the sender.
	matrix chan struct{}
	remap  chan struct{}

	// wg counts session goroutines; tests wait on it to prove none leaks.
	wg sync.WaitGroup
}

// newCaptureRunner builds the runner. enabled is control_windows at start;
// m must already be installed in h with SetMachine.
func newCaptureRunner(
	ctx context.Context,
	h *network.Handler,
	m *network.Machine,
	store *state.Store,
	deps captureDeps,
	settings func() captureSettings,
	saveToken func(string) error,
	enabled bool,
) *captureRunner {
	if deps.after == nil {
		deps.after = time.After
	}
	if deps.stableWait == 0 {
		deps.stableWait = captureStableWait
	}
	r := &captureRunner{
		ctx: ctx, h: h, m: m, store: store, deps: deps,
		settings: settings, saveToken: saveToken,
		enabled: enabled,
		matrix:  make(chan struct{}, 1),
		remap:   make(chan struct{}, 1),
	}
	if !enabled {
		// The Machine starts with capture allowed; latch it off once so
		// it matches the config. Later calls happen only on real changes.
		h.Do(func() { m.SetCaptureEnabled(false) })
	}
	return r
}

// connected is called by connectLoop once a connection has been adopted.
func (r *captureRunner) connected(p capturePeer) {
	if r == nil {
		return
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.stopLocked(stopPeerLost) // a leftover would be a bug; never run two
	r.mu.Lock()
	r.peer = &p
	run := r.enabled && !r.denied && !r.closed
	r.mu.Unlock()
	if run {
		r.startLocked(p)
	}
}

// disconnected is called by connectLoop when the connection has ended,
// including on shutdown. It returns once the session is torn down.
func (r *captureRunner) disconnected() {
	if r == nil {
		return
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.Lock()
	r.peer = nil
	r.mu.Unlock()
	r.stopLocked(stopPeerLost)
}

// shutdown tears the capture down while the connection is still up, so the
// Machine's last packets — key-ups for anything held, HideMouse — reach the
// peer before the daemon says ByeBye and closes the socket. Keys released on
// a closed socket stay stuck on Windows. It waits at most
// captureShutdownWait; the teardown carries on in the background after that
// and finishes once the closed socket unblocks the handler.
func (r *captureRunner) shutdown() {
	if r == nil {
		return
	}
	done := make(chan struct{})
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(done)
		r.opMu.Lock()
		defer r.opMu.Unlock()
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		r.stopLocked(stopPeerLost)
	}()
	select {
	case <-done:
	case <-r.deps.after(captureShutdownWait):
		slog.Warn("capture teardown is taking too long; closing the connection anyway")
	}
}

// setPeerAspect applies a new windows_screen to the session in progress, if
// any; later sessions read it from the settings.
func (r *captureRunner) setPeerAspect(aspect float64) {
	if r == nil {
		return
	}
	r.h.Do(func() {
		if r.m.Ctrl != nil {
			r.m.Ctrl.PeerAspect = aspect
		}
	})
}

// setEnabled follows the control_windows toggle. Turning it off returns once
// the session is closed.
func (r *captureRunner) setEnabled(on bool) {
	if r == nil {
		return
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.Lock()
	changed := r.enabled != on
	r.enabled = on
	if on {
		// Setting the toggle again is the user asking for the dialog.
		r.denied = false
	}
	p := r.peer
	r.mu.Unlock()

	if on {
		if changed {
			// Only on a real change: a redundant true would wipe the
			// Machine's memory of released activations.
			r.h.Do(func() { r.m.SetCaptureEnabled(true) })
		}
		r.mu.Lock()
		closed := r.closed
		r.mu.Unlock()
		if p != nil && !closed && !r.runningLocked() {
			r.startLocked(*p)
		}
		return
	}
	if !changed {
		return
	}
	cs := r.stopLocked(stopToggleOff)
	if cs != nil {
		cs.mu.Lock()
		done := cs.toggledOff
		cs.mu.Unlock()
		if done {
			return
		}
	}
	r.h.Do(func() { r.m.SetCaptureEnabled(false) })
}

// matrixChanged is Handler.OnMatrix. It runs under the handler's lock, so it
// only leaves a note for the session goroutine.
func (r *captureRunner) matrixChanged() { poke(r.matrix) }

// SetMapper makes the runner a watchDisplays sink: a display change re-arms
// the barrier. The mapper itself is for injected input and is ignored here.
func (r *captureRunner) SetMapper(input.Mapper) { poke(r.remap) }

// wait blocks until no session goroutine is running.
func (r *captureRunner) wait() { r.wg.Wait() }

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (r *captureRunner) runningLocked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur != nil && !r.cur.finished()
}

// startLocked starts a session goroutine. Called with opMu held.
func (r *captureRunner) startLocked(p capturePeer) {
	ctx, cancel := context.WithCancel(r.ctx)
	cs := &captureSession{cancel: cancel, done: make(chan struct{})}
	r.mu.Lock()
	r.cur = cs
	r.mu.Unlock()
	r.wg.Add(1)
	go r.runSession(ctx, cs, p)
}

// stopLocked stops the current session, if any, and waits for its teardown.
// Called with opMu held, never inside h.Do.
func (r *captureRunner) stopLocked(why stopReason) *captureSession {
	r.mu.Lock()
	cs := r.cur
	r.cur = nil
	r.mu.Unlock()
	if cs == nil {
		return nil
	}
	cs.mu.Lock()
	cs.reason = why
	cs.mu.Unlock()
	cs.cancel()
	<-cs.done
	return cs
}

// report publishes a capture failure. msg starts with "capture:", which is
// how the applet tells these from connection errors.
func (r *captureRunner) report(msg string) {
	slog.Warn("reverse control unavailable", "reason", msg)
	r.store.Update(func(s *state.Snapshot) { s.LastError = msg })
}

// clearReport removes a capture failure once the session is armed, leaving
// any other error alone.
func (r *captureRunner) clearReport() {
	r.store.Update(func(s *state.Snapshot) {
		if strings.HasPrefix(s.LastError, "capture:") {
			s.LastError = ""
		}
	})
}

// captureFailure formats a failed step for LastError without doubling the
// "capture:" prefix the capture package already puts on its errors.
func captureFailure(step string, err error) string {
	return "capture: " + step + ": " + strings.TrimPrefix(err.Error(), "capture: ")
}

// retryDelay is the back-off for the n-th consecutive retry: 1 s, 2 s, 4 s,
// ... up to 30 s. No jitter: there is one session, so nothing to spread out,
// and a near-zero delay would make a flapping portal a tight loop.
func retryDelay(n int) time.Duration {
	d := captureRetryBase
	for i := 0; i < n && d < captureRetryMax; i++ {
		d *= 2
	}
	return min(d, captureRetryMax)
}

// zoneMapper is the Controller's mapper over the armed zone (R10): delta
// scaling, the entry point and the return point all use the screen that
// faces the peer, not the whole desktop.
func zoneMapper(z capture.Zone) input.Mapper {
	r := display.Rect{X: int(z.X), Y: int(z.Y), W: int(z.W), H: int(z.H)}
	return input.NewMapper(r, r)
}

// zoneOf returns the zone BarrierFor put b on.
func zoneOf(zones []capture.Zone, edge input.Edge, b capture.Barrier) (capture.Zone, bool) {
	for _, z := range zones {
		if zb, err := capture.BarrierFor([]capture.Zone{z}, edge, b.ID); err == nil && zb == b {
			return z, true
		}
	}
	return capture.Zone{}, false
}

// sessionControl adapts a capture.Session to network.CaptureControl. Every
// call gets its own bounded context, independent of the session goroutine's:
// the Machine releases the pointer during teardown, after that context is
// cancelled, and the Release must still go out.
type sessionControl struct{ s capture.Session }

func (c *sessionControl) Enable() error {
	ctx, cancel := context.WithTimeout(context.Background(), captureCallTimeout)
	defer cancel()
	return c.s.Enable(ctx)
}

func (c *sessionControl) Disable() error {
	ctx, cancel := context.WithTimeout(context.Background(), captureCallTimeout)
	defer cancel()
	return c.s.Disable(ctx)
}

func (c *sessionControl) Release(id uint32, x, y float64) error {
	ctx, cancel := context.WithTimeout(context.Background(), captureCallTimeout)
	defer cancel()
	return c.s.Release(ctx, id, x, y)
}
