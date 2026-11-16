// internal/network/direction.go
package network

import (
	"errors"
	"log/slog"

	"github.com/mamounalghaslan/plasma-mwb/internal/capture"
	"github.com/mamounalghaslan/plasma-mwb/internal/capture/ei"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
)

// Direction says which way input flows between this machine and the peer.
type Direction int

const (
	// DirLocal: each machine drives itself. The capture barrier is armed.
	DirLocal Direction = iota
	// DirRemoteHere: the peer drives this machine and the handler injects
	// its packets. The barrier stays armed: only this machine's own pointer
	// can hit it, and when it does the person here is taking over.
	DirRemoteHere
	// DirHereRemote: this machine drives the peer. Local input is captured
	// and forwarded through the Controller; nothing is injected here.
	DirHereRemote
)

func (d Direction) String() string {
	switch d {
	case DirLocal:
		return "local"
	case DirRemoteHere:
		return "remote-here"
	case DirHereRemote:
		return "here-remote"
	}
	return "unknown"
}

// CaptureControl is the narrow view of capture.Session the state machine
// needs. Implemented by the daemon's session adapter and by test fakes.
// Release's coordinates are global compositor coordinates.
type CaptureControl interface {
	Enable() error
	Disable() error
	Release(activationID uint32, x, y float64) error
}

// ErrCaptureDisconnected is returned by OnCaptureEvent when the ei connection
// has ended. The session cannot deliver input any more, so the daemon must
// tear it down and build a new one.
var ErrCaptureDisconnected = errors.New("capture: ei connection ended")

// maxPending bounds the events buffered between StartEmulating and the
// portal's Activated. KWin sends two or three motion frames in that gap; a
// buffer that fills is a sign Activated is not coming.
const maxPending = 256

// Machine owns the direction of input between this machine and the peer and
// every transition between the three states. Its inputs are packets from the
// peer (via the Handler), captured ei events, and portal signals.
//
// Serialisation contract: every method, and every write to the exported
// fields once the Machine is installed, must be serialised with
// Handler.HandlePacket. Packet handling holds the handler's lock, and the
// daemon makes its capture-event and portal-signal calls inside Handler.Do,
// so Machine carries no locking of its own.
type Machine struct {
	Ctrl     *Controller
	Capture  CaptureControl // nil when reverse control is off
	Edge     input.Edge     // the armed edge (towards the peer)
	Zone     capture.Zone   // the screen the barrier sits on, for clamping and normalizing
	OnChange func(Direction)

	dir Direction

	// activationID is the capture to Release. It comes from Activated, or
	// from StartEmulating's sequence (which KWin sets to the same id) when
	// Activated has not been processed yet.
	activationID uint32
	// emulating is set between ei StartEmulating and StopEmulating: KWin is
	// holding the pointer, whether or not Activated has arrived.
	emulating bool

	// buffering is set from StartEmulating in Local until Activated; pending
	// holds the input seen meanwhile, replayed after the entry move.
	buffering bool
	pending   []ei.Event

	// lastPinned is the edge the virtual cursor was pinned against after the
	// previous motion, for the "pinned twice and pushed" return rule.
	lastPinned input.Edge

	// off is set by SetCaptureEnabled(false): the session is being closed,
	// so nothing may arm it or drive the peer from it.
	off bool

	// released lists the most recent activation ids this machine released or
	// handed over. The portal's Activated trails ei by a few frames, so a
	// capture released early (R12) can still have its Activated in flight;
	// it must be released again, not entered. It also tells a stale
	// Deactivated from the escape hatch.
	released []uint32
	// halted is set when the peer or the ei connection is gone: an Activated
	// with no fresh StartEmulating behind it belongs to the old session.
	// Cleared by a StartEmulating, OnArmed or SetCaptureEnabled(true).
	halted bool

	// observe is the owning Handler's hook, called after OnChange.
	observe func(Direction)
}

// Dir returns the current direction.
func (m *Machine) Dir() Direction { return m.dir }

// HasFocus reports whether the peer drives this machine: the meaning the old
// boolean focus flag had.
func (m *Machine) HasFocus() bool { return m.dir == DirRemoteHere }

// capturing reports whether reverse control is usable at all.
func (m *Machine) capturing() bool { return m.Capture != nil && m.Ctrl != nil && !m.off }

func (m *Machine) setDir(d Direction) {
	if m.dir == d {
		return
	}
	slog.Debug("input direction changed", "from", m.dir, "to", d)
	if m.dir == DirHereRemote && m.Ctrl != nil {
		// Every exit from driving the peer already leaves or releases the
		// held input, which stops the repeat; this keeps it so whatever
		// path a future change adds.
		m.Ctrl.stopRepeat()
	}
	m.dir = d
	if m.OnChange != nil {
		m.OnChange(d)
	}
	if m.observe != nil {
		m.observe(d)
	}
}

func (m *Machine) dropPending() {
	m.buffering = false
	m.pending = nil
}

// maxReleased bounds the released-id history. Only the last few captures can
// still have signals in flight.
const maxReleased = 16

func (m *Machine) markReleased(id uint32) {
	if m.wasReleased(id) {
		return
	}
	if len(m.released) == maxReleased {
		m.released = append(m.released[:0], m.released[1:]...)
	}
	m.released = append(m.released, id)
}

func (m *Machine) wasReleased(id uint32) bool {
	for _, r := range m.released {
		if r == id {
			return true
		}
	}
	return false
}

// forgetReleased drops id from the history: a StartEmulating carrying it is
// a new capture (a rebuilt session may reuse ids).
func (m *Machine) forgetReleased(id uint32) {
	for i, r := range m.released {
		if r == id {
			m.released = append(m.released[:i], m.released[i+1:]...)
			return
		}
	}
}

// OnArmed tells the machine a freshly built session has been armed: no signal
// from an earlier session can be pending any more. Optional with KWin, whose
// StartEmulating precedes Activated and re-opens the gate by itself.
func (m *Machine) OnArmed() {
	m.halted = false
	m.released = nil
}

// refuseEntry says why an activation must not drive the peer, or "".
func (m *Machine) refuseEntry(id uint32) string {
	switch {
	case m.off:
		return "control_windows is off"
	case m.Ctrl == nil || m.Ctrl.Peer == nil:
		return "no peer to drive"
	case m.wasReleased(id):
		return "capture already released"
	case m.halted:
		return "session ended"
	}
	return ""
}

// OnActivated handles the portal's Activated: the pointer crossed the barrier
// at (x, y), global compositor coordinates just past the edge.
func (m *Machine) OnActivated(id uint32, x, y float64) {
	if m.Capture == nil {
		return
	}
	if m.Zone.W == 0 || m.Zone.H == 0 {
		// Nothing to normalize against: we cannot drive the peer, but KWin
		// is holding the pointer, so give it straight back.
		slog.Warn("activation with no zone configured; releasing", "id", id)
		m.release(id, x, y)
		return
	}
	cx, cy := m.clampToZone(x, y)
	if m.dir == DirRemoteHere && m.refuseEntry(id) == "" {
		// Seen only where no StartEmulating came first (KWin sends one, and
		// it already took over): this machine's own pointer hit the barrier.
		m.localTakeover(id)
	}
	if why := m.refuseEntry(id); why != "" {
		// KWin is holding the pointer for a capture we cannot or must not
		// drive: hand it straight back just inside our edge.
		slog.Debug("not entering the peer; releasing the capture", "id", id, "reason", why)
		rx, ry := m.insideEdge(cx, cy)
		m.release(id, rx, ry)
		m.markReleased(id)
		if m.dir != DirHereRemote && id == m.activationID {
			m.emulating = false
			m.dropPending()
		}
		return
	}
	if m.dir == DirHereRemote {
		// A second activation without a deactivation should not happen.
		// Close the first session cleanly so nothing stays held on the peer,
		// and remember its id so a late Deactivated for it is seen as stale.
		m.leave()
		m.markReleased(m.activationID)
	}

	nx := int32((cx - float64(m.Zone.X)) * absMax / float64(m.Zone.W))
	ny := int32((cy - float64(m.Zone.Y)) * absMax / float64(m.Zone.H))
	if err := m.Ctrl.Enter(m.Edge, nx, ny); err != nil {
		slog.Debug("entry move failed", "err", err)
	}
	m.activationID = id
	m.lastPinned = input.EdgeNone
	// The handler's hand-back throttle (lastSwitch) is deliberately not set
	// on Local -> HereRemote. It exists to ignore stragglers after asking the
	// peer to take control, and here there are none to ignore: while we
	// drive the peer only a Mouse packet addressed to us counts as a
	// takeover, and that is always the Windows user crossing back.
	m.setDir(DirHereRemote)

	pending := m.pending
	m.dropPending()
	for _, ev := range pending {
		if m.dir != DirHereRemote {
			break
		}
		if err := m.forward(ev); err != nil {
			slog.Debug("replaying buffered input failed", "err", err)
		}
	}
}

// OnDeactivated handles the portal's Deactivated: the compositor ended the
// capture (KWin's Meta+Shift+Escape lands here). The capture is already over
// and the session stays enabled, so there is nothing to Release or Enable.
//
// A Deactivated for a capture we already released can arrive after the next
// capture has started; it must not touch the new one. While driving the peer
// any other id is honoured, because the escape hatch must always work.
func (m *Machine) OnDeactivated(id uint32) {
	if !m.capturing() {
		return
	}
	stale := id != m.activationID
	if m.dir == DirHereRemote {
		stale = stale && m.wasReleased(id)
	}
	if stale {
		slog.Debug("ignoring Deactivated for an earlier capture", "id", id, "current", m.activationID)
		return
	}
	m.emulating = false
	m.dropPending()
	if m.dir == DirHereRemote {
		m.leave()
		m.setDir(DirLocal)
	}
}

// OnDisabled handles the portal's Disabled: the session will deliver nothing
// until enabled again. The capture is already over, so no Release.
func (m *Machine) OnDisabled() {
	if !m.capturing() {
		return
	}
	m.emulating = false
	m.dropPending()
	if m.dir != DirHereRemote {
		// Outside a capture the daemon owns arming (it may be mid re-arm
		// after a zone change).
		slog.Debug("capture disabled outside a capture", "direction", m.dir)
		return
	}
	m.leave()
	m.setDir(DirLocal)
	m.enable()
}

// OnCaptureEvent handles one ei event. It returns ErrCaptureDisconnected for
// Disconnected, and otherwise the first error sending to the peer.
func (m *Machine) OnCaptureEvent(ev ei.Event) error {
	if !m.capturing() {
		return nil
	}
	switch ev.Kind {
	case ei.Disconnected:
		m.forceLocal()
		m.halted = true
		return ErrCaptureDisconnected
	case ei.StartEmulating:
		if m.dir == DirRemoteHere {
			m.localTakeover(ev.Sequence)
		}
		m.halted = false
		m.forgetReleased(ev.Sequence)
		m.emulating = true
		if m.dir != DirHereRemote {
			m.activationID = ev.Sequence
		}
		if m.dir == DirLocal {
			m.buffering = true
			m.pending = nil
		}
		return nil
	case ei.StopEmulating:
		m.emulating = false
		m.dropPending()
		return nil
	case ei.Motion, ei.Button, ei.Scroll, ei.ScrollDiscrete, ei.Key:
	default:
		return nil // frames, modifiers, device bookkeeping: nothing to forward
	}

	switch m.dir {
	case DirHereRemote:
		return m.forward(ev)
	case DirLocal:
		if !m.buffering {
			slog.Debug("dropping captured input outside a capture", "kind", ev.Kind)
			return nil
		}
		if len(m.pending) >= maxPending {
			slog.Warn("captured input buffered too long without Activated; dropping it",
				"events", len(m.pending))
			m.dropPending()
			return nil
		}
		m.pending = append(m.pending, ev)
	default:
		slog.Debug("dropping captured input while the peer drives us", "kind", ev.Kind)
	}
	return nil
}

// forward sends one input event to the peer, and applies the return rule to
// motion.
func (m *Machine) forward(ev ei.Event) error {
	switch ev.Kind {
	case ei.Motion:
		dx, dy := float64(ev.DX), float64(ev.DY)
		pinned, err := m.Ctrl.Motion(dx, dy)
		back := mirror(m.Edge)
		// KWin's own barrier test: switch only when the cursor was already
		// against the edge facing us and is pushed into it again, never on
		// the motion that first reaches it.
		if pinned == back && m.lastPinned == back && pushesInto(back, dx, dy) {
			m.returnLocal()
			return err
		}
		m.lastPinned = pinned
		return err
	case ei.Button:
		return m.Ctrl.Button(ev.Button, ev.Pressed)
	case ei.Scroll:
		return m.Ctrl.Scroll(float64(ev.DX), float64(ev.DY))
	case ei.ScrollDiscrete:
		return m.Ctrl.ScrollDiscrete(int32(ev.DX), int32(ev.DY))
	case ei.Key:
		return m.Ctrl.Key(uint16(ev.Key), ev.Pressed)
	}
	return nil
}

// returnLocal hands the pointer back after it came home across the peer's
// edge: close the peer's session and let KWin put the pointer just inside our
// edge at the matching height.
func (m *Machine) returnLocal() {
	x, y := m.returnPoint()
	m.leave()
	m.release(m.activationID, x, y)
	m.markReleased(m.activationID)
	m.emulating = false
	m.setDir(DirLocal)
}

// localTakeover handles a capture starting while the peer drives us. The
// barrier stays armed in DirRemoteHere, and only this machine's own pointer
// can reach it: the virtual mouse the peer drives is absolute, and KWin tests
// barriers on relative motion only. So this is the person here picking up
// their own mouse and pushing it through the edge, and the capture goes on
// as from Local: buffered until Activated, then entered.
//
// Releasing it instead, as an earlier version did, hung the pointer: the
// StartEmulating comes before the portal's Activated, and KDE's portal refuses
// a Release until then ("Session is not activated"), so KWin went on holding
// the pointer until Meta+Shift+Escape.
func (m *Machine) localTakeover(id uint32) {
	slog.Debug("this machine's pointer hit the edge while the peer drives us; taking over", "id", id)
	m.setDir(DirLocal)
}

// OnPeerInput is called by the handler for Mouse, Keyboard or MachineSwitched
// addressed to us: the peer is driving this machine.
func (m *Machine) OnPeerInput() {
	if m.dir == DirRemoteHere {
		return
	}
	if m.capturing() {
		switch {
		case m.dir == DirHereRemote:
			// The Windows user reached their own edge while we drove them.
			// Windows has already switched, so its cursor must stay visible:
			// release what we hold there but send no HideMouse.
			x, y := m.returnPoint()
			if err := m.Ctrl.ReleaseHeld(); err != nil {
				slog.Debug("releasing held input on takeover failed", "err", err)
			}
			m.release(m.activationID, x, y)
			m.markReleased(m.activationID)
		case m.emulating:
			x, y := m.edgeMidpoint()
			m.release(m.activationID, x, y)
			m.markReleased(m.activationID)
		}
		m.emulating = false
		m.dropPending()
		// The barrier stays armed: the person here must still be able to
		// push their own pointer through it (see localTakeover). Disable
		// would not stop KWin anyway: KDE's portal answers it with enable.
	}
	m.setDir(DirRemoteHere)
}

// OnSwitchedBack is called when the peer stops driving this machine: after
// the handler asked it to take control back (NextMachine, relative mode), or
// when it said so itself with HideMouse (absolute mode). The barrier stayed
// armed throughout, so there is nothing to re-arm.
func (m *Machine) OnSwitchedBack() {
	if m.dir != DirRemoteHere {
		return
	}
	m.setDir(DirLocal)
}

// OnPeerLost is called when the connection to the peer ends.
func (m *Machine) OnPeerLost() {
	if m.capturing() {
		m.forceLocal()
		m.disable()
	}
	m.halted = true
	m.setDir(DirLocal)
}

// SetCaptureEnabled follows the control_windows toggle. Turning it off ends
// any capture as a lost peer would and disarms the session, which the daemon
// then closes; the machine ignores capture input from then on. Turning it on
// only lifts that latch: arming a session (barriers, EIS, then Enable, in
// that order) is the daemon's job, so the machine does not Enable here.
//
// Unlike a lost peer, turning it off does not end DirRemoteHere: the peer
// is still driving this machine.
func (m *Machine) SetCaptureEnabled(on bool) {
	if on {
		// The daemon builds a new session for this; nothing from the old
		// one can be pending.
		m.off = false
		m.OnArmed()
		return
	}
	if m.capturing() {
		m.forceLocal()
		m.disable()
	}
	m.off = true
}

// forceLocal ends any capture in progress, from any state, and goes Local
// unless the peer drives us. KWin may already be holding the pointer
// (StartEmulating seen) before Activated is processed, so that case releases
// too: a capture is never abandoned with the pointer dead.
func (m *Machine) forceLocal() {
	switch {
	case m.dir == DirHereRemote:
		x, y := m.returnPoint()
		m.leave()
		m.release(m.activationID, x, y)
		m.markReleased(m.activationID)
		m.setDir(DirLocal)
	case m.emulating:
		x, y := m.edgeMidpoint()
		m.release(m.activationID, x, y)
		m.markReleased(m.activationID)
	}
	m.emulating = false
	m.dropPending()
	m.lastPinned = input.EdgeNone
}

func (m *Machine) leave() {
	if err := m.Ctrl.Leave(); err != nil {
		slog.Debug("leaving the peer failed", "err", err)
	}
}

func (m *Machine) release(id uint32, x, y float64) {
	if err := m.Capture.Release(id, x, y); err != nil {
		slog.Warn("capture release failed", "id", id, "err", err)
	}
}

func (m *Machine) enable() {
	if err := m.Capture.Enable(); err != nil {
		slog.Warn("capture enable failed", "err", err)
	}
}

func (m *Machine) disable() {
	if err := m.Capture.Disable(); err != nil {
		slog.Debug("capture disable failed", "err", err)
	}
}

// absMax is the top of MWB's normalized coordinate range.
const absMax = 65535

// clampToZone pulls a global position into the zone's pixels. KWin reports
// the activation point past the edge by the crossing delta, so x beyond the
// zone is the normal case.
func (m *Machine) clampToZone(x, y float64) (float64, float64) {
	z := m.Zone
	return clampF(x, float64(z.X), float64(z.X)+float64(z.W)-1),
		clampF(y, float64(z.Y), float64(z.Y)+float64(z.H)-1)
}

// returnPoint is where the local pointer reappears: input.JumpPixels inside
// the armed edge, with the other axis mapped back from the peer's cursor so
// the pointer comes home at the height (or column) it left the peer at.
func (m *Machine) returnPoint() (float64, float64) {
	cx, cy := m.Ctrl.Position()
	z := m.Zone
	x := float64(z.X) + float64(cx)*float64(z.W)/absMax
	y := float64(z.Y) + float64(cy)*float64(z.H)/absMax
	return m.insideEdge(x, y)
}

// edgeMidpoint is the release point when the capture never reached the peer
// (Activated not processed yet), so no cursor position is known.
func (m *Machine) edgeMidpoint() (float64, float64) {
	z := m.Zone
	return m.insideEdge(float64(z.X)+float64(z.W)/2, float64(z.Y)+float64(z.H)/2)
}

// insideEdge clamps (x, y) into the zone and moves the armed edge's axis to
// input.JumpPixels inside it.
func (m *Machine) insideEdge(x, y float64) (float64, float64) {
	x, y = m.clampToZone(x, y)
	z := m.Zone
	const jump = input.JumpPixels
	switch m.Edge {
	case input.EdgeRight:
		x = float64(z.X) + float64(z.W) - jump
	case input.EdgeLeft:
		x = float64(z.X) + jump
	case input.EdgeBottom:
		y = float64(z.Y) + float64(z.H) - jump
	case input.EdgeTop:
		y = float64(z.Y) + jump
	}
	return x, y
}

func clampF(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// mirror is the peer's edge that faces us when we left by e.
func mirror(e input.Edge) input.Edge {
	switch e {
	case input.EdgeLeft:
		return input.EdgeRight
	case input.EdgeRight:
		return input.EdgeLeft
	case input.EdgeTop:
		return input.EdgeBottom
	case input.EdgeBottom:
		return input.EdgeTop
	}
	return input.EdgeNone
}

// pushesInto reports whether a motion of (dx, dy) presses against edge e.
func pushesInto(e input.Edge, dx, dy float64) bool {
	switch e {
	case input.EdgeLeft:
		return dx < 0
	case input.EdgeRight:
		return dx > 0
	case input.EdgeTop:
		return dy < 0
	case input.EdgeBottom:
		return dy > 0
	}
	return false
}
