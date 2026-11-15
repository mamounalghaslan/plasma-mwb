// internal/network/handler.go
package network

import (
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// MouseDevice is the interface for mouse injection.
type MouseDevice interface {
	MoveTo(x, y int32) error
	ButtonDown(button uint16) error
	ButtonUp(button uint16) error
	Wheel(delta int32) error
}

// KeyboardDevice is the interface for keyboard injection.
type KeyboardDevice interface {
	KeyDown(code uint16) error
	KeyUp(code uint16) error
}

// Handler processes incoming MWB packets and injects input events.
//
// Serialisation: HandlePacket, the deferred peer-lost reset and every Do
// callback run under one mutex, seq. ReceiveLoop is blocked on the socket
// most of the time, so a queue drained between packets would need its own
// wake-up through that read; a mutex gives the same guarantee — the direction
// Machine and the matrix are only ever touched by one caller at a time — with
// no extra goroutine and no allocation per captured event. Fields documented
// as "ReceiveLoop's goroutine only" may therefore also be touched inside Do.
type Handler struct {
	Mouse    MouseDevice
	Keyboard KeyboardDevice

	// seq serialises HandlePacket, peerLost and Do; see the type comment.
	seq sync.Mutex

	// mu guards mapper. The display watcher rewrites it from its own goroutine
	// whenever a monitor is plugged in or removed, while ReceiveLoop reads it
	// on every pointer packet. It was a plain field while connectLoop was the
	// only writer and ran on ReceiveLoop's own goroutine; the watcher makes
	// that no longer true.
	mu     sync.RWMutex
	mapper input.Mapper

	Cursor input.Cursor

	// peer is the connection to answer on, rewritten by ReceiveLoop as
	// connections come and go. Guarded by mu because the daemon holds one
	// Handler across reconnects.
	peer PeerConn

	// entryEdge is the desktop boundary the peer sits behind, learned from the
	// absolute packet that opens every switch to us. lastSwitch throttles the
	// switch-back request. Both are touched only from ReceiveLoop's goroutine,
	// which is the sole caller of HandlePacket.
	entryEdge  input.Edge
	lastSwitch time.Time
	lastPinned input.Edge

	// matrix is the peer-broadcast machine layout, written and read only on
	// ReceiveLoop's goroutine.
	matrix machineMatrix

	// LocalName is how this daemon appears in the peer's machine matrix.
	//
	// It is seeded before the daemon starts and then re-set from each new
	// connection's handshake name, because the applet can rename this machine
	// through SetConfig while the daemon runs.
	//
	// Still lock-free: connectLoop writes it immediately before calling
	// ReceiveLoop, which it calls synchronously, and every read (switchesAt and
	// handleMatrix, both reached only from HandlePacket) happens inside that
	// call — one goroutine throughout.
	LocalName string

	// dir owns the direction of input; see SetMachine. It shares the
	// handler's goroutine (see Machine).
	dir *Machine

	// OnDirection is called on every direction transition of Machine,
	// whatever caused it: peer packets, captured input or portal signals.
	// Optional; a nil sink just means nobody is listening. Called under the
	// handler's lock, from ReceiveLoop or from a Do callback, so it must not
	// call back into the handler. It replaces the old boolean focus callback:
	// DirRemoteHere is what "focus" used to mean.
	OnDirection func(Direction)

	// OnMatrix is called, under the handler's lock, each time a complete
	// machine layout has been received. Optional. It must not block or call
	// back into the handler; the daemon uses it to wake its capture runner,
	// which picks the capture edge from the layout. Set it before ReceiveLoop
	// starts.
	OnMatrix func()

	// now is the clock behind the hand-back throttle; nil means time.Now.
	// Tests substitute a fake so they need not sleep.
	now func() time.Time

	logged int // raw-coordinate samples logged this process

	// nextMachineNoted is set once this connection's NextMachine hint has
	// been logged; peerLost clears it.
	nextMachineNoted bool

	// injectedKeys and injectedButtons are what the peer holds down in our
	// injector: evdev codes pressed and not yet released. A HideMouse hand-back
	// releases them, as MWB's own receiver does, so a key the peer was
	// holding when it switched away cannot stay stuck here.
	injectedKeys    map[uint16]struct{}
	injectedButtons map[uint16]struct{}
}

// PeerConn is the part of *Conn the handler needs in order to talk back.
type PeerConn interface {
	SendPacket(*protocol.Packet) error
	LocalMachineID() uint32
}

// switchThrottle mirrors MWB's own 100ms guard in Common.SendNextMachine,
// whose comment names this exact situation: "Move Mouse relatively mode, slow
// machine/network, quick/busy hand". A pointer held against the edge would
// otherwise re-request the switch on every packet.
const switchThrottle = 100 * time.Millisecond

// SetPeer records the connection to answer on. Safe to call from any goroutine.
func (h *Handler) SetPeer(p PeerConn) {
	h.mu.Lock()
	h.peer = p
	h.mu.Unlock()
}

func (h *Handler) currentPeer() PeerConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.peer
}

// SetMapper republishes the coordinate mapper. Safe to call from any goroutine.
func (h *Handler) SetMapper(m input.Mapper) {
	h.mu.Lock()
	h.mapper = m
	h.mu.Unlock()
}

// currentMapper returns the mapper in force for this packet. It is read once
// per pointer event so a layout change mid-stream cannot apply to one axis and
// not the other.
func (h *Handler) currentMapper() input.Mapper {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.mapper
}

// move injects pointer motion. Relative packets are replayed as absolute
// positions so the uinput device can stay ABS-only.
func (h *Handler) move(x, y int32) error {
	// Sample the first few raw coordinates: this is what confirms the
	// 0..65535 normalization assumption against a live peer.
	if h.logged < 10 {
		slog.Debug("raw mouse coordinates", "x", x, "y", y, "relative", input.IsRelative(x, y))
		h.logged++
	}

	m := h.currentMapper()

	var mx, my int32
	if input.IsRelative(x, y) {
		dx, dy := input.RelativeDelta(x, y)
		sx, sy := m.ScaleDelta(dx, dy)
		mx, my = h.Cursor.ApplyDelta(sx, sy)
	} else {
		mx, my = m.MapAbsolute(x, y)
		h.Cursor.Set(mx, my)

		// Every switch to this machine opens with an absolute position just
		// inside the boundary we share with the peer. That is the only hint we
		// get about where the peer is, and it is the edge the pointer has to
		// leave by to go back.
		h.entryEdge = input.NearestEdge(mx, my)
	}
	return h.Mouse.MoveTo(mx, my)
}

// Do runs fn serialised with HandlePacket: nothing else touches the direction
// Machine or the matrix while it runs. The daemon's capture goroutine routes
// every Machine call through it. fn must not call HandlePacket or Do.
func (h *Handler) Do(fn func()) {
	h.seq.Lock()
	defer h.seq.Unlock()
	fn()
}

// EdgeTowards returns the local edge that leads to the machine named peer in
// the peer-broadcast layout, as seen by the machine named self, or EdgeNone
// when the layout is missing, untrusted, or does not put peer next to self.
// Call it inside Do.
func (h *Handler) EdgeTowards(self, peer string) input.Edge {
	return h.matrix.edgeTowards(self, peer)
}

// HandlePacket dispatches a packet to the appropriate handler.
func (h *Handler) HandlePacket(pkt *protocol.Packet) {
	h.seq.Lock()
	defer h.seq.Unlock()
	h.handlePacket(pkt)
}

func (h *Handler) handlePacket(pkt *protocol.Packet) {
	switch pkt.Type {
	case protocol.Mouse:
		h.handleMouse(pkt)
	case protocol.Keyboard:
		h.handleKeyboard(pkt)
	case protocol.MachineSwitched:
		// The peer announces a switch to the machine gaining control, and it
		// arrives a few milliseconds ahead of the first input packet, so this
		// is the earliest notice the daemon gets. Other machines' switches are
		// not ours to act on.
		//
		// While this machine drives the peer the announcement is not a
		// takeover: Windows may announce our own entry, and treating that as
		// a takeover would bounce control straight back on every crossing.
		// Only a Mouse packet addressed to us hands control back then.
		//
		// With reverse control on, the announcement is not a takeover in any
		// direction: right after we hand control back from the peer, Windows
		// broadcasts that this machine is active again (seen live, ~10 ms
		// after the hand-back), which is indistinguishable from Windows
		// switching to us. Its first Mouse packet follows within milliseconds
		// when Windows really does take over, so wait for that.
		if pkt.Des == h.localMachineID() || pkt.Des == protocol.IDAll {
			if h.machine().capturing() {
				slog.Debug("ignoring MachineSwitched while reverse control is on",
					"des", pkt.Des, "direction", h.machine().Dir())
				return
			}
			h.machine().OnPeerInput()
		}
	case protocol.NextMachine:
		h.nextMachineFromPeer(pkt)
	case protocol.HideMouse:
		h.hideMouseFromPeer(pkt)
	case protocol.Hello, protocol.Awake, protocol.HandshakeAck:
		// expected control packets — ignore silently
	default:
		if pkt.Type&protocol.Matrix == protocol.Matrix {
			h.handleMatrix(pkt)
			return
		}
		slog.Debug("unhandled packet type", "type", pkt.Type)
	}
}

// SetMachine installs the direction state machine the daemon configured
// (Controller, capture session, edge, zone) and routes its transitions to
// OnDirection. Without one the handler uses a bare Machine, which only ever
// moves between DirLocal and DirRemoteHere. Call it from ReceiveLoop's
// goroutine, or before ReceiveLoop starts.
func (h *Handler) SetMachine(m *Machine) {
	m.observe = h.directionChanged
	h.dir = m
}

// Machine returns the direction state machine, creating a bare one if none
// was installed.
func (h *Handler) Machine() *Machine { return h.machine() }

func (h *Handler) machine() *Machine {
	if h.dir == nil {
		h.SetMachine(&Machine{})
	}
	return h.dir
}

func (h *Handler) directionChanged(d Direction) {
	if h.OnDirection != nil {
		h.OnDirection(d)
	}
}

// HasFocus reports whether the peer is driving this machine. Call it from
// ReceiveLoop's goroutine.
func (h *Handler) HasFocus() bool { return h.machine().HasFocus() }

// peerLost resets the direction when the connection ends. A link that drops
// while either machine drives the other must not leave the indicator stuck,
// the barrier armed with no peer, or the pointer captured.
func (h *Handler) peerLost() {
	h.seq.Lock()
	defer h.seq.Unlock()
	h.nextMachineNoted = false
	h.machine().OnPeerLost()
}

// nextMachineFromPeer handles a NextMachine the peer sent us. MWB's controlled
// machine sends it to its controller when "Move mouse relatively" is on: it
// only sees deltas, so it asks the controller to switch rather than switching
// itself. This machine always sends absolute positions and decides the return
// itself, so relative mode on the peer is unsupported. The request is
// ignored: the direction stays as it is and nothing is sent back. It is
// logged once per connection, not per packet, with the fix.
func (h *Handler) nextMachineFromPeer(pkt *protocol.Packet) {
	if h.nextMachineNoted {
		slog.Debug("ignoring NextMachine from the peer", "src", pkt.Src)
		return
	}
	h.nextMachineNoted = true
	slog.Info(`the peer asked this machine to switch (NextMachine), which it does when "Move mouse relatively" is on; ignoring it. Turn that setting off in Mouse Without Borders on the peer`,
		"src", pkt.Src, "direction", h.machine().Dir())
}

func (h *Handler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// localMachineID returns the ID this daemon announced, or 0 between
// connections.
func (h *Handler) localMachineID() uint32 {
	if p := h.currentPeer(); p != nil {
		return p.LocalMachineID()
	}
	return 0
}

// focusFromInput moves the direction to DirRemoteHere because input arrived.
// Input only reaches the active machine, so its arrival is proof — including
// while we drive the peer, where handleMouse lets only a Mouse packet
// addressed to us through: the peer's user reached their own edge and took
// control back.
//
// It is suppressed briefly after a hand-back. The peer keeps sending for a
// moment after being asked to take control, and those stragglers would
// otherwise flip the direction straight back and disarm capture.
//
// It reports whether the packet may be injected: never while this machine is
// driving the peer, since the pointer is not ours to move then.
func (h *Handler) focusFromInput() bool {
	m := h.machine()
	if h.lastSwitch.IsZero() || h.clock().Sub(h.lastSwitch) >= switchThrottle {
		m.OnPeerInput()
	}
	if m.Dir() == DirHereRemote {
		slog.Debug("dropping peer input while driving the peer")
		return false
	}
	return true
}

func (h *Handler) handleMouse(pkt *protocol.Packet) {
	// While we drive the peer, a Mouse packet addressed to us is the peer's
	// user crossing back: the one packet that is a takeover. Anything else
	// is not ours.
	if h.machine().Dir() == DirHereRemote && pkt.Des != h.localMachineID() {
		slog.Debug("dropping peer mouse packet not addressed to us while driving the peer", "des", pkt.Des)
		return
	}
	if !h.focusFromInput() {
		return
	}
	md := pkt.Mouse
	var err error
	switch int(md.DwFlags) {
	case protocol.WM_MOUSEMOVE:
		err = h.move(md.X, md.Y)
		if err == nil && input.IsRelative(md.X, md.Y) {
			h.switchBackIfAtEdge(pkt.Src)
		}
	case protocol.WM_LBUTTONDOWN:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.buttonDown(input.BTN_LEFT)
		}
	case protocol.WM_LBUTTONUP:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.buttonUp(input.BTN_LEFT)
		}
	case protocol.WM_RBUTTONDOWN:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.buttonDown(input.BTN_RIGHT)
		}
	case protocol.WM_RBUTTONUP:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.buttonUp(input.BTN_RIGHT)
		}
	case protocol.WM_MBUTTONDOWN:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.buttonDown(input.BTN_MIDDLE)
		}
	case protocol.WM_MBUTTONUP:
		if err = h.move(md.X, md.Y); err == nil {
			err = h.buttonUp(input.BTN_MIDDLE)
		}
	case protocol.WM_MOUSEWHEEL:
		delta := md.WheelDelta / 120
		if delta == 0 && md.WheelDelta > 0 {
			delta = 1
		} else if delta == 0 && md.WheelDelta < 0 {
			delta = -1
		}
		err = h.Mouse.Wheel(delta)
	default:
		slog.Debug("unhandled mouse event", "flags", md.DwFlags)
		return
	}
	if err != nil {
		slog.Error("mouse input error", "err", err)
	}
}

// buttonDown injects a press and remembers it for releaseInjected.
func (h *Handler) buttonDown(btn uint16) error {
	if err := h.Mouse.ButtonDown(btn); err != nil {
		return err
	}
	if h.injectedButtons == nil {
		h.injectedButtons = make(map[uint16]struct{})
	}
	h.injectedButtons[btn] = struct{}{}
	return nil
}

// buttonUp injects a release and forgets the press.
func (h *Handler) buttonUp(btn uint16) error {
	delete(h.injectedButtons, btn)
	return h.Mouse.ButtonUp(btn)
}

// releaseInjected releases every key and button the peer still holds in our
// injector, in code order, and forgets them. Every release is attempted.
func (h *Handler) releaseInjected() {
	keys := make([]uint16, 0, len(h.injectedKeys))
	for k := range h.injectedKeys {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	buttons := make([]uint16, 0, len(h.injectedButtons))
	for b := range h.injectedButtons {
		buttons = append(buttons, b)
	}
	slices.Sort(buttons)
	h.injectedKeys, h.injectedButtons = nil, nil
	for _, k := range keys {
		if err := h.Keyboard.KeyUp(k); err != nil {
			slog.Debug("releasing a held key failed", "code", k, "err", err)
		}
	}
	for _, b := range buttons {
		if err := h.Mouse.ButtonUp(b); err != nil {
			slog.Debug("releasing a held button failed", "button", b, "err", err)
		}
	}
}

// hideMouseFromPeer handles HideMouse, which the peer sends the machine it
// stops driving. In MWB's default absolute mode the peer decides the switch
// back itself, so this is the only notice that it has: while the peer drives
// us it is the hand-back, and the barrier is re-armed exactly as after our
// own switch-back request. Like MWB's receiver, it also releases whatever the
// peer left held here. In any other direction, or addressed to another
// machine, it changes nothing.
func (h *Handler) hideMouseFromPeer(pkt *protocol.Packet) {
	if pkt.Des != h.localMachineID() && pkt.Des != protocol.IDAll {
		slog.Debug("ignoring HideMouse for another machine", "des", pkt.Des)
		return
	}
	m := h.machine()
	if m.Dir() != DirRemoteHere {
		slog.Debug("ignoring HideMouse", "direction", m.Dir())
		return
	}
	h.releaseInjected()
	m.OnSwitchedBack()
}

// switchBackIfAtEdge hands control to the peer when the pointer runs into the
// boundary they share.
//
// Only relative motion needs this. When the peer sends absolute coordinates it
// computes them itself and knows when the pointer has reached the edge, so it
// switches without being told. With "Move mouse relatively" enabled it sends
// nothing but deltas and cannot know where the pointer ended up — MWB pushes
// the check onto the controlled machine, and without it the pointer is simply
// trapped here.
func (h *Handler) switchBackIfAtEdge(host uint32) {
	edge := h.Cursor.PinnedEdge()
	if edge != h.lastPinned {
		h.lastPinned = edge
		if edge != input.EdgeNone {
			slog.Debug("pointer reached an edge",
				"edge", edge, "switches", h.switchesAt(edge),
				"layoutKnown", h.matrix.usable(), "entryEdge", h.entryEdge)
		}
	}
	if edge == input.EdgeNone || !h.switchesAt(edge) {
		return
	}
	peer := h.currentPeer()
	if peer == nil {
		return
	}
	now := h.clock()
	if now.Sub(h.lastSwitch) < switchThrottle {
		return
	}
	h.lastSwitch = now

	x, y := h.Cursor.Position()
	sx, sy := h.currentMapper().SwitchPoint(edge, x, y)

	// MWB's Common.SendNextMachine: the destination is the machine that has
	// been driving us, the requested position rides in the mouse payload, and
	// the machine to switch to goes in WheelDelta. With two machines the peer
	// is both the host and the destination.
	pkt := &protocol.Packet{
		Type: protocol.NextMachine,
		Src:  peer.LocalMachineID(),
		Des:  host,
	}
	pkt.Mouse.X, pkt.Mouse.Y = sx, sy
	pkt.Mouse.WheelDelta = int32(host)

	slog.Debug("pointer hit the shared edge; handing control back",
		"edge", edge, "to", host, "at", [2]int32{sx, sy})

	if err := peer.SendPacket(pkt); err != nil {
		slog.Debug("switch-back send failed; connection is going down", "err", err)
		return
	}

	// This machine asked to give control away, so it is its own again now.
	// There is no packet saying so: the peer announces switches only to the
	// machine gaining control, never to the one losing it.
	h.machine().OnSwitchedBack()
}

// handleMatrix folds a broadcast layout slot into the machine matrix.
func (h *Handler) handleMatrix(pkt *protocol.Packet) {
	if !h.matrix.update(pkt) {
		return
	}
	slog.Info("machine layout received",
		"machines", h.matrix.names, "wraps", h.matrix.circle, "oneRow", h.matrix.oneRow,
		"self", h.LocalName,
		"left", h.matrix.leftOf(h.LocalName), "right", h.matrix.rightOf(h.LocalName))
	if h.OnMatrix != nil {
		h.OnMatrix()
	}
}

// switchesAt reports whether running into edge should hand control to another
// machine.
//
// Three sources, most trustworthy first. The matrix is what MWB itself uses, so
// it wins when the peer has sent one that names this machine — a layout this
// daemon does not appear in cannot answer for it. Failing that, the edge the pointer
// entered by is the edge it can leave by. Failing both, any edge switches:
// being unable to get back to the other machine at all is a worse failure than
// an unexpected switch, and the daemon restarting while the pointer sits on
// this machine hits exactly that case — there is no entry packet to learn from
// and no way to earn one without first leaving.
func (h *Handler) switchesAt(edge input.Edge) bool {
	if h.matrix.usable() && h.matrix.slotOf(h.LocalName) >= 0 {
		switch edge {
		case input.EdgeLeft:
			return h.matrix.leftOf(h.LocalName) != ""
		case input.EdgeRight:
			return h.matrix.rightOf(h.LocalName) != ""
		default:
			// A one-row layout has no machines above or below.
			return false
		}
	}
	if h.entryEdge != input.EdgeNone {
		return edge == h.entryEdge
	}
	return true
}

func (h *Handler) handleKeyboard(pkt *protocol.Packet) {
	// Keys are never a takeover: only the peer's pointer crossing back is.
	if h.machine().Dir() == DirHereRemote {
		slog.Debug("dropping peer keyboard packet while driving the peer")
		return
	}
	if !h.focusFromInput() {
		return
	}
	kd := pkt.Keyboard
	keyCode, ok := input.VKToKeyCode(kd.WVk)
	if !ok {
		slog.Debug("unknown VK code", "vk", kd.WVk)
		return
	}
	var err error
	isUp := (kd.DwFlags & protocol.LLKHF_UP) != 0
	if isUp {
		err = h.Keyboard.KeyUp(keyCode)
		delete(h.injectedKeys, keyCode)
	} else if err = h.Keyboard.KeyDown(keyCode); err == nil {
		if h.injectedKeys == nil {
			h.injectedKeys = make(map[uint16]struct{})
		}
		h.injectedKeys[keyCode] = struct{}{}
	}
	if err != nil {
		slog.Error("keyboard input error", "err", err)
	}
}
