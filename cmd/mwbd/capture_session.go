// cmd/mwbd/capture_session.go
//
// What one capture session goroutine does, from choosing the edge to closing
// the portal session. See capture.go for when sessions start and stop.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/capture"
	"github.com/mamounalghaslan/plasma-mwb/internal/capture/ei"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/network"
)

// maxDrain bounds how much queued input a teardown feeds to the Machine. It
// only has to catch what was already in flight, and a user still moving the
// mouse must not keep the teardown going.
const maxDrain = 1024

// armedSession is one open portal session and what was built on it.
type armedSession struct {
	sess    capture.Session
	events  <-chan ei.Event
	closeEI func() error
	ctl     *sessionControl
	ctrl    *network.Controller
	edge    input.Edge
	zone    capture.Zone
}

// finalStep is what the teardown tells the Machine before detaching it.
type finalStep int

const (
	finalPeerLost  finalStep = iota // the peer is gone: OnPeerLost
	finalToggleOff                  // control_windows off: SetCaptureEnabled(false)
	finalDied                       // the session failed or died; the peer is still here
)

// runSession is one session goroutine: it lives until the runner stops it or
// it fails in a way only a new connection or toggle can fix.
func (r *captureRunner) runSession(ctx context.Context, cs *captureSession, p capturePeer) {
	defer r.wg.Done()
	defer close(cs.done)

	if p.remoteID == 0 {
		r.report("capture: the peer did not announce its machine id; reconnect to try again")
		return
	}
	set := r.settings()
	edge, ok := r.waitForEdge(ctx, p, set.edge)
	if !ok {
		return
	}

	retries := 0
	// rebuilding is set once a session that worked has died. The first open
	// and arm give up on failure, which is reported: the cause (no portal, a
	// rejected barrier) needs the user, and a reconnect or the toggle tries
	// again. A rebuild instead keeps trying with a growing back-off, because
	// what killed the session (the portal backend or the compositor
	// restarting) is usually still coming back up, and LastError keeps
	// saying the session is down meanwhile. A refusal in the consent dialog
	// is the user's answer and is never retried.
	rebuilding := false
	for {
		a, err := r.open(ctx, rebuilding)
		if err == nil {
			if err = r.arm(ctx, a, p, edge); err != nil {
				r.end(ctx, cs, a)
				if ctx.Err() == nil && !rebuilding {
					r.report(err.Error())
				}
			}
		}
		if err != nil {
			if ctx.Err() != nil || !rebuilding || errors.Is(err, capture.ErrConsentDenied) {
				return // reported by open or above
			}
			d := retryDelay(retries)
			retries++
			slog.Warn("capture: building a new session failed; trying again", "err", err, "in", d)
			if !r.sleep(ctx, d) {
				return
			}
			continue
		}
		r.clearReport()
		slog.Info("reverse control armed", "edge", a.edge, "zone", a.zone, "peer", p.remote)

		healthy := r.pump(ctx, a, p, set.edge)
		edge = a.edge
		r.end(ctx, cs, a)
		if ctx.Err() != nil {
			return
		}
		// pump returns with ctx alive only when the session died: the ei
		// connection or the portal session is gone. The peer still is.
		if healthy {
			retries = 0 // it worked for a while: start the back-off over
		}
		rebuilding = true
		r.report(captureLostMsg)
		d := retryDelay(retries)
		retries++
		slog.Info("capture session ended; building a new one", "in", d)
		if !r.sleep(ctx, d) {
			return
		}
	}
}

// sleep waits d on the runner's clock; false means ctx ended first.
func (r *captureRunner) sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-r.deps.after(d):
		return true
	}
}

// end tears a down with the final Machine call the situation calls for. A
// live context means the session failed or died while the peer is still
// connected; a cancelled one means the runner stopped it, and says why.
func (r *captureRunner) end(ctx context.Context, cs *captureSession, a *armedSession) {
	final := finalDied
	if ctx.Err() != nil {
		final = finalPeerLost
		if cs.stopReason() == stopToggleOff {
			final = finalToggleOff
		}
	}
	r.teardown(a, final)
	if final == finalToggleOff {
		// setEnabled must not repeat it.
		cs.mu.Lock()
		cs.toggledOff = true
		cs.mu.Unlock()
	}
}

// edgeTowards asks the peer's layout which of our edges leads to it.
func (r *captureRunner) edgeTowards(p capturePeer) input.Edge {
	var e input.Edge
	r.h.Do(func() { e = r.h.EdgeTowards(p.local, p.remote) })
	return e
}

// waitForEdge returns the edge to arm. control_edge wins; otherwise the
// peer's layout decides, waited for up to edgeWait. After that the failure is
// reported once, and a layout that still arrives later arms after all.
func (r *captureRunner) waitForEdge(ctx context.Context, p capturePeer, override string) (input.Edge, bool) {
	if override != "" {
		e, err := parseEdge(override)
		if err != nil {
			r.report(captureFailure("control_edge", err))
			return input.EdgeNone, false
		}
		return e, true
	}
	var timeout <-chan time.Time
	reported := false
	for {
		if e := r.edgeTowards(p); e != input.EdgeNone {
			return e, true
		}
		if timeout == nil && !reported {
			timeout = r.deps.after(r.deps.edgeWait)
		}
		select {
		case <-ctx.Done():
			return input.EdgeNone, false
		case <-r.matrix:
		case <-timeout:
			timeout, reported = nil, true
			r.report(captureNoEdgePrefix + p.remote + "; set control_edge")
		}
	}
}

// open creates the portal session (the consent dialog, unless the stored
// token is still good) and persists the token it returns. A failure is
// reported, except while rebuilding, when only a refusal or a missing portal
// is: the caller retries anything else, and LastError already says the
// session is down.
func (r *captureRunner) open(ctx context.Context, rebuilding bool) (*armedSession, error) {
	old := r.settings().token
	sess, err := r.deps.open(ctx, old)
	if err != nil {
		switch {
		case ctx.Err() != nil:
		case errors.Is(err, capture.ErrConsentDenied):
			r.mu.Lock()
			r.denied = true
			r.mu.Unlock()
			r.report(captureDeniedMsg)
		case errors.Is(err, capture.ErrPortalUnavailable):
			// Also while rebuilding: the portal may be gone for good, and
			// this says so rather than "session ended". The caller keeps
			// retrying at the capped back-off in case it comes back.
			if !rebuilding {
				slog.Info("capture: no input capture portal", "err", err)
			}
			r.report(capturePortalMissingMsg)
		case rebuilding:
		default:
			r.report(captureFailure("open the input capture session", err))
		}
		return nil, err
	}
	if ctx.Err() != nil {
		// Stopped while the dialog was up. The session goes unused, but an
		// approval given meanwhile is kept, or the dialog comes back on the
		// next start.
		if got := sess.RestoreToken(); got != "" && got != old {
			if err := r.saveToken(got); err != nil {
				slog.Warn("could not save the capture restore token", "err", err)
			}
		}
		_ = sess.Close()
		return nil, ctx.Err()
	}
	r.persistToken(old, sess)
	return &armedSession{sess: sess, ctl: &sessionControl{s: sess}}, nil
}

// persistToken saves a new token, and clears a stored one the portal did not
// hand back: KWin issues one only when the dialog's remember option is ticked.
// A version 1 portal (Plasma 6.1 to 6.6) has no tokens and no such option.
func (r *captureRunner) persistToken(old string, sess capture.Session) {
	got := sess.RestoreToken()
	switch {
	case got != "":
	case sess.Version() < 2:
		slog.Info("capture: this Plasma version cannot remember the approval; the permission dialog appears on each connection",
			"portal_version", sess.Version())
	default:
		slog.Info("capture: approval not remembered; tick the remember option in the permission dialog to skip it next time")
	}
	if got == old {
		return
	}
	if err := r.saveToken(got); err != nil {
		slog.Warn("could not save the capture restore token", "err", err)
	}
}

// place puts the barrier on edge and returns the zone it sits on.
func (r *captureRunner) place(ctx context.Context, sess capture.Session, edge input.Edge) (capture.Zone, error) {
	cctx, cancel := context.WithTimeout(ctx, captureCallTimeout)
	defer cancel()
	zones, set, err := sess.Zones(cctx)
	if err != nil {
		return capture.Zone{}, errors.New(captureFailure("read the screen layout", err))
	}
	b, err := capture.BarrierFor(zones, edge, captureBarrierID)
	if err != nil {
		return capture.Zone{}, errors.New(captureFailure("place the barrier", err))
	}
	failed, err := sess.SetBarriers(cctx, set, b)
	if err != nil {
		return capture.Zone{}, errors.New(captureFailure("set the barrier", err))
	}
	if len(failed) > 0 {
		return capture.Zone{}, fmt.Errorf("capture: the portal rejected the barrier on the %s edge", edge)
	}
	z, _ := zoneOf(zones, edge, b)
	return z, nil
}

// arm runs the portal's fixed order on a fresh session: barrier, EIS fd, ei
// handshake, then Enable. The Machine is wired up before Enable, so it is
// ready for the first Activated.
func (r *captureRunner) arm(ctx context.Context, a *armedSession, p capturePeer, edge input.Edge) error {
	zone, err := r.place(ctx, a.sess, edge)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, captureCallTimeout)
	fd, err := a.sess.EISFD(cctx)
	cancel()
	if err != nil {
		return errors.New(captureFailure("connect to ei", err))
	}
	events, closeEI, err := r.deps.dialEI(ctx, fd)
	if err != nil {
		return errors.New(captureFailure("ei handshake", err))
	}
	a.events, a.closeEI = events, closeEI
	a.edge, a.zone = edge, zone
	// Peer is set before Enable: the Controller dereferences it on the
	// first activation.
	a.ctrl = &network.Controller{Peer: p.conn, Des: p.remoteID, Mapper: zoneMapper(zone), Do: r.h.Do,
		PeerAspect: r.settings().peerAspect}
	r.install(a)
	if err := r.enableIfIdle(a); err != nil {
		return errors.New(captureFailure("enable the barrier", err))
	}
	return nil
}

// install points the Machine at the session.
func (r *captureRunner) install(a *armedSession) {
	r.h.Do(func() {
		r.m.Capture = a.ctl
		r.m.Ctrl = a.ctrl
		r.m.Edge = a.edge
		r.m.Zone = a.zone
	})
}

// enableIfIdle arms the barrier unless we are driving the peer, and tells
// the Machine the session is fresh. It arms while the peer drives us too: the
// person here must be able to push their own pointer through the edge and
// take over. The direction check and Enable share one Do, so a capture cannot
// slip in between.
func (r *captureRunner) enableIfIdle(a *armedSession) error {
	var err error
	r.h.Do(func() {
		if r.m.Dir() != network.DirHereRemote {
			if err = a.ctl.Enable(); err != nil {
				return
			}
		}
		r.m.OnArmed()
	})
	return err
}

// pump feeds the session's ei events and portal signals to the Machine until
// the runner stops it (ctx done) or the session dies. It reports whether the
// session proved healthy: it stayed up for the stability window, or it
// captured the pointer.
func (r *captureRunner) pump(ctx context.Context, a *armedSession, p capturePeer, override string) (healthy bool) {
	m := r.m
	sigs := a.sess.Signals()
	var reenable <-chan time.Time
	stable := r.deps.after(r.deps.stableWait)
	retries := 0
	for {
		select {
		case <-ctx.Done():
			return healthy

		case <-stable:
			stable = nil
			healthy = true

		case ev, ok := <-a.events:
			if !ok {
				slog.Warn("capture: the ei connection closed")
				return healthy
			}
			// The hot path: one Do per event. Do takes a non-escaping
			// func, so this closure lives on the stack.
			var err error
			r.h.Do(func() { err = m.OnCaptureEvent(ev) })
			if errors.Is(err, network.ErrCaptureDisconnected) {
				slog.Warn("capture: the ei connection ended", "reason", ev.Reason, "explanation", ev.Explanation)
				return healthy
			}
			if err != nil {
				slog.Debug("forwarding captured input failed", "err", err)
			}

		case sig, ok := <-sigs:
			if !ok {
				slog.Warn("capture: the portal ended the session")
				return healthy
			}
			switch sig.Kind {
			case capture.ZonesChanged:
				if r.rearm(ctx, a, p, override, "zones changed") {
					retries = 0
				}
				reenable = nil // the re-arm enabled it; a second Enable would be redundant
			case capture.Disabled:
				idle := false
				r.h.Do(func() {
					idle = m.Dir() != network.DirHereRemote
					m.OnDisabled()
				})
				if idle {
					// The backend gave up on an idle session. The Machine
					// leaves arming to us; do it after a back-off so a
					// portal that keeps disabling cannot spin us.
					reenable = r.deps.after(retryDelay(retries))
					retries++
				}
			default:
				if sig.Kind == capture.Activated {
					retries = 0
					healthy = true
				}
				r.h.Do(func() { deliver(m, sig) })
			}

		case <-reenable:
			reenable = nil
			var err error
			r.h.Do(func() {
				if m.Dir() == network.DirHereRemote {
					return // a capture since; its end re-enables
				}
				if err = a.ctl.Enable(); err == nil {
					m.OnArmed()
				}
			})
			if err != nil {
				slog.Warn("capture: re-enabling the barrier failed", "err", err)
				reenable = r.deps.after(retryDelay(retries))
				retries++
			}

		case <-r.matrix:
			if override != "" {
				continue
			}
			if e := r.edgeTowards(p); e != input.EdgeNone && e != a.edge {
				if r.rearm(ctx, a, p, override, "the peer moved to the "+e.String()) {
					retries = 0
				}
				reenable = nil
			}

		case <-r.remap:
			if r.rearm(ctx, a, p, override, "display layout changed") {
				retries = 0
			}
			reenable = nil
		}
	}
}

// deliver hands one portal signal to the Machine. ZonesChanged is the
// runner's business, not the Machine's.
func deliver(m *network.Machine, sig capture.Signal) {
	switch sig.Kind {
	case capture.Activated:
		m.OnActivated(sig.ActivationID, sig.X, sig.Y)
	case capture.Deactivated:
		m.OnDeactivated(sig.ActivationID)
	case capture.Disabled:
		m.OnDisabled()
	}
}

// rearm moves the barrier after the outputs (or the layout) changed: return
// to Local first if we are driving the peer, disarm, place the barrier
// again, rebuild the zone and mapper, and enable. A failure is reported and
// the session stays open, disarmed: the next change tries again.
func (r *captureRunner) rearm(ctx context.Context, a *armedSession, p capturePeer, override, why string) bool {
	slog.Info("re-arming reverse control", "why", why)
	r.h.Do(func() {
		// First feed the Machine what is already queued, as teardown does:
		// an Activated left in the queue would otherwise arrive after the
		// OnArmed below has wiped the Machine's memory of releasing it, and
		// be entered. Unless we are already driving the peer, the
		// Controller's peer is detached for the drain, so a capture that
		// began on the old barrier is refused (released once, inside the
		// edge) rather than entered and immediately left again. Local and
		// RemoteHere send nothing to the peer while draining, so the nil
		// peer is never dereferenced.
		if r.m.Dir() == network.DirHereRemote {
			r.drain(a)
		} else {
			peer := a.ctrl.Peer
			a.ctrl.Peer = nil
			r.drain(a)
			a.ctrl.Peer = peer
		}
		// RemoteHere holds no capture and must stay RemoteHere: the peer
		// still drives us. Anything else ends a capture in progress
		// (releasing the pointer) and disables.
		if r.m.Dir() != network.DirRemoteHere {
			r.m.OnPeerLost()
		}
	})
	edge := a.edge
	if override == "" {
		if e := r.edgeTowards(p); e != input.EdgeNone {
			edge = e
		}
	}
	zone, err := r.place(ctx, a.sess, edge)
	if err != nil {
		if ctx.Err() == nil {
			r.report(err.Error())
		}
		return false
	}
	r.h.Do(func() {
		a.edge, a.zone = edge, zone
		a.ctrl.Mapper = zoneMapper(zone)
		r.m.Edge, r.m.Zone = edge, zone
	})
	if err := r.enableIfIdle(a); err != nil {
		r.report(captureFailure("enable the barrier", err))
		return false
	}
	r.clearReport()
	return true
}

// teardown ends a session. Inside one Do it first feeds the Machine whatever
// was already queued, so a capture KWin started (StartEmulating, Activated)
// is seen and released rather than abandoned with the pointer held; then
// makes the final call; then detaches the Machine. Outside it closes the
// portal session and the ei client. Every step is attempted; the first error
// is logged.
func (r *captureRunner) teardown(a *armedSession, final finalStep) {
	m := r.m
	r.h.Do(func() {
		r.drain(a)
		switch final {
		case finalToggleOff:
			m.SetCaptureEnabled(false)
		case finalDied:
			if m.Dir() != network.DirRemoteHere {
				m.OnPeerLost()
			}
		default:
			m.OnPeerLost()
		}
		if m.Capture == network.CaptureControl(a.ctl) {
			m.Capture, m.Ctrl = nil, nil
		}
	})
	var first error
	if err := a.sess.Close(); err != nil {
		first = err
	}
	if a.closeEI != nil {
		if err := a.closeEI(); err != nil && first == nil {
			first = err
		}
	}
	if first != nil {
		slog.Warn("closing the capture session failed", "err", first)
	}
}

// drain feeds already-queued events and signals to the Machine without
// blocking. Call it inside Do.
//
// The ei queue goes first: KWin sends StartEmulating ahead of the portal's
// Activated for the same capture, and the Machine relies on that order (a
// StartEmulating seen after its own Activated would make it forget it had
// already released that capture). Picking between the two queues at random,
// as a select would, could release a capture twice.
func (r *captureRunner) drain(a *armedSession) {
	n := 0
	for evs := a.events; evs != nil && n < maxDrain; n++ {
		select {
		case ev, ok := <-evs:
			if !ok {
				evs = nil
				continue
			}
			_ = r.m.OnCaptureEvent(ev)
		default:
			evs = nil
		}
	}
	for sigs := a.sess.Signals(); sigs != nil && n < maxDrain; n++ {
		select {
		case sig, ok := <-sigs:
			if !ok {
				sigs = nil
				continue
			}
			deliver(r.m, sig)
		default:
			sigs = nil
		}
	}
}
