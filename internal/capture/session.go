// internal/capture/session.go
//
// Package capture lets the daemon take over this machine's mouse and keyboard
// through the xdg InputCapture portal.
//
// The portal only manages the policy: where the pointer barrier is, when
// capture starts and stops, and who may capture at all. The input events
// themselves travel over an ei connection whose fd the portal hands out; that
// protocol lives in the ei subpackage and is joined to this one by the caller.
package capture

import (
	"context"
	"errors"
)

// Zone is one output's rectangle in the portal's coordinate space, as returned
// by GetZones.
type Zone struct {
	W, H uint32
	X, Y int32
}

// Barrier is a straight pointer barrier. The coordinates are inclusive on both
// ends, as the portal specifies them: a barrier from x=0 to x=1 is two pixels
// wide.
type Barrier struct {
	ID             uint32
	X1, Y1, X2, Y2 int32
}

// SignalKind identifies which portal signal a Signal carries.
type SignalKind int

const (
	// Activated means the pointer crossed a barrier and input is now being
	// delivered over ei. Carries ActivationID, BarrierID, X and Y.
	Activated SignalKind = iota + 1
	// Deactivated means the compositor ended the capture. Carries ActivationID.
	Deactivated
	// Disabled means the session will deliver nothing until Enable is called
	// again; the user hit the compositor's escape shortcut, or the backend gave
	// up.
	Disabled
	// ZonesChanged means the outputs changed: fetch the zones again and place
	// the barriers again. Carries ZoneSet.
	ZonesChanged
)

func (k SignalKind) String() string {
	switch k {
	case Activated:
		return "activated"
	case Deactivated:
		return "deactivated"
	case Disabled:
		return "disabled"
	case ZonesChanged:
		return "zones-changed"
	}
	return "unknown"
}

// Signal is one portal notification, flattened so consumers switch on Kind
// instead of unpacking D-Bus variants.
type Signal struct {
	Kind         SignalKind
	ActivationID uint32
	// BarrierID is the barrier that fired, after correcting for KWin 6.7.0
	// reporting it in the activation_id slot. 0 means it could not be
	// determined.
	BarrierID uint32
	// X and Y are the portal's cursor_position verbatim. They are NOT clamped:
	// on KWin 6.7 the pointer position is reported plus the delta that crossed
	// the edge, so it can lie far outside every zone. Clamping into the zone is
	// the consumer's job, because only it knows which zone it is leaving.
	X, Y    float64
	ZoneSet uint32
}

// Options configures Open.
type Options struct {
	// RestoreToken is the token a previous session returned; "" on first run.
	// Presenting it lets the portal skip the consent dialog.
	RestoreToken string
	// ClientName is used in log lines. The portal identifies the caller by its
	// app_id, not by this.
	ClientName string
}

// Session is one InputCapture portal session. Methods other than Signals and
// Close fail after Close.
type Session interface {
	// RestoreToken is the token returned by Start; persist it. It is empty on
	// portals older than version 2, which have no tokens.
	RestoreToken() string
	// Version is the InputCapture portal version the session was opened on.
	// Below 2 there are no restore tokens, so the approval cannot be
	// remembered.
	Version() uint32
	// EISFD returns the fd from ConnectToEIS. The portal requires this before
	// Enable and allows it once per session, so it errors after either. The
	// caller owns the returned fd.
	EISFD(ctx context.Context) (int, error)
	// Zones returns the current zones and the zone_set id that SetBarriers
	// must be given.
	Zones(ctx context.Context) ([]Zone, uint32, error)
	// SetBarriers replaces all barriers and returns the ids the portal
	// rejected. Setting barriers suspends the session: call Enable afterwards.
	SetBarriers(ctx context.Context, zoneSet uint32, b ...Barrier) (failed []uint32, err error)
	// Enable arms the barriers.
	Enable(ctx context.Context) error
	// Disable disarms the barriers. The portal sends no Disabled signal for it.
	Disable(ctx context.Context) error
	// Release ends the capture identified by activationID and asks the
	// compositor to put the pointer at (x, y).
	Release(ctx context.Context, activationID uint32, x, y float64) error
	// Signals delivers portal notifications in arrival order. It is closed
	// when the session ends, by Close or by the portal.
	Signals() <-chan Signal
	// Close ends the session. It is safe to call more than once.
	Close() error
}

// ErrConsentDenied means the user (or a stored policy) refused input capture.
var ErrConsentDenied = errors.New("capture: consent denied")

// ErrNoOuterEdge means the requested edge cannot carry a barrier unambiguously.
var ErrNoOuterEdge = errors.New("capture: edge is shared with another output")

// ErrPortalUnavailable means the desktop offers no usable InputCapture portal:
// no portal service at all, one without the InputCapture interface (X11
// sessions, Plasma before 6.1, other desktops), or one reporting version 0.
// Other failures of the version query, a timeout say, are not this.
var ErrPortalUnavailable = errors.New("capture: input capture portal not available")

// ErrClosed is returned by calls on a session that has been closed.
var ErrClosed = errors.New("capture: session closed")
