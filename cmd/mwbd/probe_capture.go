// cmd/mwbd/probe_capture.go
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	godbus "github.com/godbus/dbus/v5"

	"github.com/mamounalghaslan/plasma-mwb/internal/capture"
	"github.com/mamounalghaslan/plasma-mwb/internal/capture/ei"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
)

const (
	// keyEscape is evdev KEY_ESC. Pressing it while captured ends the probe.
	keyEscape = 1

	// releaseInset is how far inside the edge the pointer is put back, matching
	// the 2 px the network handler uses when a switch hands the pointer over.
	releaseInset = 2

	// cleanupTimeout bounds the Release/Disable calls on the way out. They run
	// on a fresh context so that a cancelled parent (Ctrl+C) or an expired
	// --timeout does not skip the very calls that put the pointer back.
	cleanupTimeout = 5 * time.Second

	probeBarrierID = 1
)

// probeDeps is the seam between the probe and the real portal and ei stack, so
// the sequence can be tested with fakes. Nothing in a test may reach the real
// ones: opening the portal pops a consent dialog on the desktop.
type probeDeps struct {
	// open creates the capture session, presenting token if it is not empty.
	open func(ctx context.Context, token string) (capture.Session, error)
	// dialEI connects to the ei socket fd, runs the receive loop, and returns
	// its event stream plus a function that tears the connection down.
	dialEI func(ctx context.Context, fd int) (events <-chan ei.Event, closeEI func() error, err error)
}

// probeCapture is the --probe-capture entry point: it wires the real portal
// and ei client into runProbeCapture. It is deliberately not unit-tested.
func probeCapture(ctx context.Context, edgeArg string, timeout time.Duration, token string) error {
	edge, err := parseEdge(edgeArg)
	if err != nil {
		return err
	}
	bus, err := godbus.ConnectSessionBus()
	if err != nil {
		return fmt.Errorf("connect to session bus: %w", err)
	}
	defer func() { _ = bus.Close() }()

	deps := probeDeps{
		open: func(ctx context.Context, token string) (capture.Session, error) {
			return capture.Open(ctx, bus, capture.Options{RestoreToken: token, ClientName: "mwbd-probe"})
		},
		dialEI: func(ctx context.Context, fd int) (<-chan ei.Event, func() error, error) {
			client, err := ei.DialContext(ctx, fd, "mwbd-probe")
			if err != nil {
				return nil, nil, err
			}
			runCtx, cancel := context.WithCancel(ctx)
			events := client.Run(runCtx)
			return events, func() error {
				cancel()
				return client.Close()
			}, nil
		},
	}
	return runProbeCapture(ctx, edge, timeout, token, os.Stdout, deps)
}

// parseEdge turns the flag value into an input.Edge, using Edge.String as the
// single source of the accepted spellings.
func parseEdge(s string) (input.Edge, error) {
	for e := input.EdgeLeft; e <= input.EdgeBottom; e++ {
		if e.String() == s {
			return e, nil
		}
	}
	return input.EdgeNone, fmt.Errorf("unknown edge %q (want left, right, top or bottom)", s)
}

// clampToBarrier pins a raw activation position to the barrier's edge and
// returns it together with the point the pointer should be released at.
//
// Along the edge the coordinate is clamped into the barrier's span. Across it
// the position is pinned to the outermost pixel inside the zone, and the
// release point is releaseInset pixels further in. The raw position cannot be
// used for either: KWin 6.7 reports the pointer position plus the delta that
// crossed the edge, which can be thousands of pixels outside the zone.
func clampToBarrier(edge input.Edge, b capture.Barrier, x, y float64) (cx, cy, rx, ry float64) {
	clamp := func(v float64, lo, hi int32) float64 {
		return min(max(v, float64(lo)), float64(hi))
	}
	switch edge {
	case input.EdgeRight:
		cy = clamp(y, b.Y1, b.Y2)
		cx = float64(b.X1 - 1)
		return cx, cy, float64(b.X1 - releaseInset), cy
	case input.EdgeLeft:
		cy = clamp(y, b.Y1, b.Y2)
		cx = float64(b.X1)
		return cx, cy, cx + releaseInset, cy
	case input.EdgeTop:
		cx = clamp(x, b.X1, b.X2)
		cy = float64(b.Y1)
		return cx, cy, cx, cy + releaseInset
	default: // bottom
		cx = clamp(x, b.X1, b.X2)
		cy = float64(b.Y1 - 1)
		return cx, cy, cx, float64(b.Y1 - releaseInset)
	}
}

// capNames renders ei capabilities for the device line.
func capNames(c ei.Cap) string {
	var names []string
	for _, n := range []struct {
		c ei.Cap
		s string
	}{
		{ei.CapPointer, "pointer"}, {ei.CapPointerAbsolute, "pointer-absolute"},
		{ei.CapKeyboard, "keyboard"}, {ei.CapTouch, "touch"},
		{ei.CapScroll, "scroll"}, {ei.CapButton, "button"},
	} {
		if c&n.c != 0 {
			names = append(names, n.s)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ",")
}

func f32(v float32) string { return strconv.FormatFloat(float64(v), 'g', -1, 32) }

func pressed(p bool) string {
	if p {
		return "pressed"
	}
	return "released"
}

// probeRun holds the state that cleanup needs to know about.
type probeRun struct {
	out  io.Writer
	sess capture.Session
	edge input.Edge

	barrier capture.Barrier
	enabled bool
	closeEI func() error

	active         bool // an Activated has been seen
	activationID   uint32
	relX, relY     float64
	compositorDone bool // the compositor ended the capture; Release is best effort
}

// runProbeCapture is the whole --probe-capture sequence. Every exit path after
// the session opens goes through cleanup, which attempts every step and
// reports the first error, so a failed or interrupted probe still puts the
// pointer back.
//
// The timeout starts once the session is open, so it covers waiting for the
// pointer to reach the edge but not the time the user takes to answer the
// consent dialog. A timeout or an interrupt is a normal ending, not an error.
func runProbeCapture(ctx context.Context, edge input.Edge, timeout time.Duration, token string, out io.Writer, deps probeDeps) error {
	sess, err := deps.open(ctx, token)
	if err != nil {
		if errors.Is(err, capture.ErrConsentDenied) {
			fmt.Fprintln(out, "consent denied: input capture was refused; run again and approve the dialog")
		}
		return err
	}
	p := &probeRun{out: out, sess: sess, edge: edge}

	runErr := p.run(ctx, timeout, deps)
	cleanErr := p.cleanup()
	if runErr != nil {
		return runErr
	}
	if cleanErr != nil {
		return cleanErr
	}
	if !p.active {
		fmt.Fprintln(out, "not activated")
	}
	return nil
}

func (p *probeRun) run(parent context.Context, timeout time.Duration, deps probeDeps) error {
	out := p.out
	// The token is printed to stdout, never logged, so the user can pass it
	// back with --restore-token and skip the dialog next time.
	if t := p.sess.RestoreToken(); t != "" {
		fmt.Fprintf(out, "restore token: %s\n", t)
	} else {
		fmt.Fprintln(out, "restore token: (none; this portal does not issue one)")
	}

	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	zones, set, err := p.sess.Zones(ctx)
	if err != nil {
		return fmt.Errorf("get zones: %w", err)
	}
	for i, z := range zones {
		fmt.Fprintf(out, "zone %d: %dx%d at (%d,%d)\n", i, z.W, z.H, z.X, z.Y)
	}
	b, err := capture.BarrierFor(zones, p.edge, probeBarrierID)
	if err != nil {
		return err
	}
	p.barrier = b
	fmt.Fprintf(out, "barrier %d: (%d,%d)-(%d,%d) on the %s edge\n", b.ID, b.X1, b.Y1, b.X2, b.Y2, p.edge)
	failed, err := p.sess.SetBarriers(ctx, set, b)
	if err != nil {
		return fmt.Errorf("set barriers: %w", err)
	}
	if len(failed) > 0 {
		return fmt.Errorf("the portal rejected barrier %v on the %s edge", failed, p.edge)
	}

	fd, err := p.sess.EISFD(ctx)
	if err != nil {
		return fmt.Errorf("connect to ei: %w", err)
	}
	events, closeEI, err := deps.dialEI(ctx, fd)
	if err != nil {
		return fmt.Errorf("ei handshake: %w", err)
	}
	p.closeEI = closeEI

	p.enabled = true // set first: a failed Enable may still have armed something
	if err := p.sess.Enable(ctx); err != nil {
		return fmt.Errorf("enable: %w", err)
	}
	fmt.Fprintf(out, "armed: push the pointer into the %s edge\n", p.edge)

	return p.loop(ctx, parent, events, timeout)
}

// loop reports events until the capture ends. It returns nil for every
// ordinary ending (Escape, timeout, interrupt, Disabled, Deactivated).
func (p *probeRun) loop(ctx, parent context.Context, events <-chan ei.Event, timeout time.Duration) error {
	var (
		sigs          = p.sess.Signals()
		dx, dy        float32
		moved         bool
		pendingEscape bool // Escape arrived before the Activated that explains it
	)
	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				fmt.Fprintln(p.out, "interrupted")
			} else {
				fmt.Fprintf(p.out, "timed out after %s\n", timeout)
			}
			return nil

		case sig, ok := <-sigs:
			if !ok {
				return errors.New("the portal ended the session")
			}
			switch sig.Kind {
			case capture.Activated:
				cx, cy, rx, ry := clampToBarrier(p.edge, p.barrier, sig.X, sig.Y)
				p.active, p.activationID, p.relX, p.relY = true, sig.ActivationID, rx, ry
				fmt.Fprintf(p.out, "activated: id=%d x=%.1f y=%.1f (raw %.1f,%.1f)\n",
					sig.ActivationID, cx, cy, sig.X, sig.Y)
				if pendingEscape {
					fmt.Fprintln(p.out, "escape: releasing")
					return nil
				}
			case capture.Deactivated:
				fmt.Fprintf(p.out, "deactivated: id=%d (the compositor ended the capture)\n", sig.ActivationID)
				p.compositorDone = true
				return nil
			case capture.Disabled:
				fmt.Fprintln(p.out, "disabled: the portal ended the session's capture")
				p.compositorDone = true
				return nil
			case capture.ZonesChanged:
				fmt.Fprintf(p.out, "zones changed (zone set %d); the probe does not re-arm\n", sig.ZoneSet)
			}

		case ev, ok := <-events:
			if !ok {
				events = nil // Run closes it silently on cancellation; keep waiting on ctx
				continue
			}
			switch ev.Kind {
			case ei.Connected:
				fmt.Fprintln(p.out, "ei connected")
			case ei.Disconnected:
				return fmt.Errorf("ei disconnected: %s (reason %d)", ev.Explanation, ev.Reason)
			case ei.DeviceAdded:
				fmt.Fprintf(p.out, "device added: id=%d caps=%s\n", ev.Device, capNames(ev.Caps))
			case ei.DeviceRemoved:
				fmt.Fprintf(p.out, "device removed: id=%d\n", ev.Device)
			case ei.StartEmulating:
				fmt.Fprintf(p.out, "start emulating: sequence=%d\n", ev.Sequence)
			case ei.StopEmulating:
				fmt.Fprintln(p.out, "stop emulating")
			case ei.Motion:
				dx += ev.DX
				dy += ev.DY
				moved = true
			case ei.Frame:
				if moved {
					fmt.Fprintf(p.out, "motion dx=%s dy=%s\n", f32(dx), f32(dy))
					dx, dy, moved = 0, 0, false
				}
			case ei.Button:
				fmt.Fprintf(p.out, "button %d %s\n", ev.Button, pressed(ev.Pressed))
			case ei.Scroll:
				fmt.Fprintf(p.out, "scroll dx=%s dy=%s\n", f32(ev.DX), f32(ev.DY))
			case ei.ScrollDiscrete:
				fmt.Fprintf(p.out, "scroll-discrete dx=%s dy=%s\n", f32(ev.DX), f32(ev.DY))
			case ei.ScrollStop:
				fmt.Fprintf(p.out, "scroll-stop dx=%s dy=%s\n", f32(ev.DX), f32(ev.DY))
			case ei.Key:
				fmt.Fprintf(p.out, "key %d %s\n", ev.Key, pressed(ev.Pressed))
				if ev.Key == keyEscape && ev.Pressed {
					if p.active {
						fmt.Fprintln(p.out, "escape: releasing")
						return nil
					}
					// The portal's Activated is on another channel and may
					// simply not have been read yet. Release when it arrives.
					pendingEscape = true
				}
			case ei.Modifiers:
				fmt.Fprintf(p.out, "modifiers depressed=%d latched=%d locked=%d group=%d\n",
					ev.Depressed, ev.Latched, ev.Locked, ev.Group)
			}
		}
	}
}

// cleanup undoes everything the probe did, in the order that matters: hand the
// pointer back first, then disarm, then end the session, then drop the ei
// connection. Every step is attempted whatever an earlier one returned; the
// first error is the one reported.
func (p *probeRun) cleanup() error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	var first error
	note := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}

	if p.active {
		err := p.sess.Release(ctx, p.activationID, p.relX, p.relY)
		switch {
		case err == nil:
			fmt.Fprintf(p.out, "released: id=%d pointer back at (%g,%g)\n", p.activationID, p.relX, p.relY)
		case p.compositorDone:
			// KWin has already deactivated; a refused Release is expected.
			fmt.Fprintf(p.out, "release after the compositor ended the capture: %v (ignored)\n", err)
		default:
			note(fmt.Errorf("release: %w", err))
		}
	}
	if p.enabled {
		if err := p.sess.Disable(ctx); err != nil {
			note(fmt.Errorf("disable: %w", err))
		}
	}
	if err := p.sess.Close(); err != nil {
		note(fmt.Errorf("close session: %w", err))
	}
	if p.closeEI != nil {
		if err := p.closeEI(); err != nil {
			note(fmt.Errorf("close ei: %w", err))
		}
	}
	return first
}
