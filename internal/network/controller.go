// internal/network/controller.go
package network

import (
	"log/slog"
	"sort"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// wheelNotch is one Windows wheel detent (WHEEL_DELTA). It is also the unit of
// the ei high-resolution scroll values, which count 120ths of a notch.
const wheelNotch = 120

// buttonMsg is the WM_* pair and X-button index for one evdev button.
type buttonMsg struct {
	down, up int32
	xButton  int32 // WheelDelta for WM_XBUTTON*: 1 = XBUTTON1, 2 = XBUTTON2
}

// buttonMsgs maps evdev BTN_* codes to what Windows expects. Anything absent
// (BTN_FORWARD, BTN_BACK, ...) is not forwarded.
var buttonMsgs = map[uint32]buttonMsg{
	uint32(input.BTN_LEFT):   {down: protocol.WM_LBUTTONDOWN, up: protocol.WM_LBUTTONUP},
	uint32(input.BTN_RIGHT):  {down: protocol.WM_RBUTTONDOWN, up: protocol.WM_RBUTTONUP},
	uint32(input.BTN_MIDDLE): {down: protocol.WM_MBUTTONDOWN, up: protocol.WM_MBUTTONUP},
	uint32(input.BTN_SIDE):   {down: protocol.WM_XBUTTONDOWN, up: protocol.WM_XBUTTONUP, xButton: 1},
	uint32(input.BTN_EXTRA):  {down: protocol.WM_XBUTTONDOWN, up: protocol.WM_XBUTTONUP, xButton: 2},
}

// Controller emits packets that drive the peer while this machine holds the
// pointer. All methods run on one goroutine (the capture event loop), so it
// carries no locking.
//
// It is the mirror image of Handler: Handler turns a controller's packets into
// local input, Controller turns local input into the packets a controller
// sends. It knows nothing about the portal or about when control changes hands.
// Call Enter before anything else: the virtual cursor starts at the origin,
// which would read as pinned against the left edge.
type Controller struct {
	Peer   PeerConn
	Des    uint32       // the peer's machine id
	Mapper input.Mapper // for delta scaling and the entry point

	// cursor is where the peer's pointer is. The peer only ever gets absolute
	// coordinates, and every packet carries them, so we track the position
	// ourselves from the deltas capture hands us.
	cursor input.Cursor

	// heldKeys and heldButtons are what the peer believes is down. They are
	// released on a hand-over so a modifier pressed here cannot stay stuck on
	// the other machine. heldKeys holds evdev codes that mapped to a VK;
	// heldButtons holds evdev BTN_* codes with an entry in buttonMsgs.
	heldKeys    map[uint16]struct{}
	heldButtons map[uint32]struct{}

	// smoothX/Y accumulate smooth scroll in pixel-like units; discX/Y
	// accumulate ei high-resolution discrete scroll in 1/120 notches. Both are
	// carried until they reach a full notch.
	smoothX, smoothY float64
	discX, discY     int32

	// active is set once anything has been sent for this session, so Leave
	// sends HideMouse once and a repeated Leave sends nothing.
	active bool
}

// send builds the envelope and writes one packet.
func (c *Controller) send(p *protocol.Packet) error {
	p.Src = c.Peer.LocalMachineID()
	p.Des = c.Des
	return c.Peer.SendPacket(p)
}

// emit is send for input the peer will act on; it marks the session active so
// a later Leave knows there is a cursor to hide.
func (c *Controller) emit(p *protocol.Packet) error {
	c.active = true
	return c.send(p)
}

func (c *Controller) mouse(flags, wheel int32) *protocol.Packet {
	x, y := c.cursor.Position()
	return &protocol.Packet{
		Type:  protocol.Mouse,
		Mouse: protocol.MouseData{X: x, Y: y, WheelDelta: wheel, DwFlags: flags},
	}
}

func keyboard(vk int32, flags int32) *protocol.Packet {
	return &protocol.Packet{
		Type:     protocol.Keyboard,
		Keyboard: protocol.KeyboardData{WVk: vk, DwFlags: flags},
	}
}

// reset forgets everything a session accumulated, without telling the peer.
func (c *Controller) reset() {
	c.heldKeys = nil
	c.heldButtons = nil
	c.smoothX, c.smoothY = 0, 0
	c.discX, c.discY = 0, 0
}

// Enter sends the entry move for a pointer that left our desktop through
// edge at normalized position (x, y). It resets the virtual cursor to the
// entry point and starts a clean session: held keys, held buttons and scroll
// remainders from any earlier one are forgotten.
func (c *Controller) Enter(edge input.Edge, x, y int32) error {
	c.reset()
	ex, ey := c.Mapper.SwitchPoint(edge, x, y)
	c.cursor.Set(ex, ey)
	return c.emit(c.mouse(protocol.WM_MOUSEMOVE, 0))
}

// Motion applies a pixel delta, sends WM_MOUSEMOVE, and reports the edge the
// virtual cursor is now pinned against (EdgeNone in the middle).
//
// The delta stays fractional through scaling and the cursor carries the
// remainder, so sub-pixel motion adds up instead of vanishing. A move that
// leaves the cursor pinned is still sent: it keeps the peer's pointer where we
// think it is, and the caller decides what a pinned edge means.
func (c *Controller) Motion(dx, dy float64) (input.Edge, error) {
	sx, sy := c.Mapper.ScaleDeltaF(dx, dy)
	c.cursor.ApplyDelta(sx, sy)
	err := c.emit(c.mouse(protocol.WM_MOUSEMOVE, 0))
	return c.cursor.PinnedEdge(), err
}

// Button forwards an evdev BTN_* press or release and tracks what is held.
// Unknown buttons are ignored.
//
// A release with no matching press (capture can start mid-drag) is forwarded
// anyway, because Windows tolerates it and swallowing it could leave a button
// stuck on a press we never saw; it just never enters the held set.
func (c *Controller) Button(code uint32, pressed bool) error {
	m, ok := buttonMsgs[code]
	if !ok {
		slog.Debug("controller: ignoring unmapped button", "code", code)
		return nil
	}
	if pressed {
		if c.heldButtons == nil {
			c.heldButtons = make(map[uint32]struct{})
		}
		c.heldButtons[code] = struct{}{}
		return c.emit(c.mouse(m.down, m.xButton))
	}
	delete(c.heldButtons, code)
	return c.emit(c.mouse(m.up, m.xButton))
}

// wheel sends one WM_MOUSEWHEEL (vertical) or WM_MOUSEHWHEEL (horizontal)
// packet. Positive vertical delta means "away from the user" on Windows.
func (c *Controller) wheel(horizontal bool, delta int32) error {
	flags := int32(protocol.WM_MOUSEWHEEL)
	if horizontal {
		flags = protocol.WM_MOUSEHWHEEL
	}
	return c.emit(c.mouse(flags, delta))
}

// wheelDelta converts a scroll direction in ei terms into a Windows wheel
// delta for one notch. ei +y is down, but Windows counts scrolling up (wheel
// pushed away from the user) as positive, so vertical flips. ei +x is right
// and WM_MOUSEHWHEEL is positive to the right, so horizontal does not.
func wheelDelta(horizontal bool, positive bool) int32 {
	d := int32(wheelNotch)
	if !horizontal {
		d = -d
	}
	if !positive {
		d = -d
	}
	return d
}

// Scroll accumulates smooth scroll and sends one wheel packet per accumulated
// 120 units. The remainder is carried.
func (c *Controller) Scroll(dx, dy float64) error {
	var first error
	for _, ax := range []struct {
		horizontal bool
		acc        *float64
		d          float64
	}{
		{true, &c.smoothX, dx},
		{false, &c.smoothY, dy},
	} {
		*ax.acc += ax.d
		for *ax.acc >= wheelNotch || *ax.acc <= -wheelNotch {
			positive := *ax.acc > 0
			if positive {
				*ax.acc -= wheelNotch
			} else {
				*ax.acc += wheelNotch
			}
			if err := c.wheel(ax.horizontal, wheelDelta(ax.horizontal, positive)); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

// ScrollDiscrete takes ei scroll_discrete values, which are 1/120 notches: a
// notched wheel reports 120, but a high-resolution wheel reports small steps
// (11 per event, about eleven events per notch, on the wheel this was measured
// with). Sending a packet per event would scroll eleven times too far, so each
// axis accumulates and emits one +-120 packet per full notch.
//
// A change of direction drops that axis's remainder. Leftover downward scroll
// should not make the first upward notch arrive early.
func (c *Controller) ScrollDiscrete(dx, dy int32) error {
	var first error
	for _, ax := range []struct {
		horizontal bool
		acc        *int32
		d          int32
	}{
		{true, &c.discX, dx},
		{false, &c.discY, dy},
	} {
		if ax.d == 0 {
			continue
		}
		if (ax.d > 0) != (*ax.acc > 0) && *ax.acc != 0 {
			*ax.acc = 0
		}
		*ax.acc += ax.d
		n := *ax.acc / wheelNotch // truncates toward zero
		*ax.acc -= n * wheelNotch
		positive := n > 0
		if n < 0 {
			n = -n
		}
		for ; n > 0; n-- {
			if err := c.wheel(ax.horizontal, wheelDelta(ax.horizontal, positive)); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

// Key forwards an evdev key press or release and tracks what is held. Codes
// with no Windows VK are dropped.
func (c *Controller) Key(code uint16, pressed bool) error {
	vk, extended, ok := input.KeyCodeToVK(code)
	if !ok {
		slog.Debug("controller: dropping unmapped key", "code", code)
		return nil
	}
	var flags int32
	if extended {
		flags |= protocol.LLKHF_EXTENDED
	}
	if pressed {
		if c.heldKeys == nil {
			c.heldKeys = make(map[uint16]struct{})
		}
		c.heldKeys[code] = struct{}{}
	} else {
		delete(c.heldKeys, code)
		flags |= protocol.LLKHF_UP
	}
	return c.emit(keyboard(vk, flags))
}

// ReleaseHeld sends a key-up for every held key and a button-up for every held
// button, at the current cursor position, then forgets them. It does not send
// HideMouse: use it when the peer is about to take control back and its own
// cursor must stay visible.
//
// Every release is attempted even if one fails, the held sets are cleared
// regardless, and the first error is returned.
func (c *Controller) ReleaseHeld() error {
	keys := make([]uint16, 0, len(c.heldKeys))
	for k := range c.heldKeys {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	buttons := make([]uint32, 0, len(c.heldButtons))
	for b := range c.heldButtons {
		buttons = append(buttons, b)
	}
	sort.Slice(buttons, func(i, j int) bool { return buttons[i] < buttons[j] })

	c.heldKeys = nil
	c.heldButtons = nil

	var first error
	for _, k := range keys {
		vk, extended, _ := input.KeyCodeToVK(k) // held keys were mapped on the way in
		flags := int32(protocol.LLKHF_UP)
		if extended {
			flags |= protocol.LLKHF_EXTENDED
		}
		if err := c.send(keyboard(vk, flags)); err != nil && first == nil {
			first = err
		}
	}
	for _, b := range buttons {
		m := buttonMsgs[b]
		if err := c.send(c.mouse(m.up, m.xButton)); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Leave releases everything held, sends HideMouse to the peer, and forgets the
// session's accumulated state. HideMouse is what parks the peer's cursor and
// releases its stuck modifiers. Idempotent: once the session has been closed a
// further call sends nothing.
func (c *Controller) Leave() error {
	err := c.ReleaseHeld()
	c.smoothX, c.smoothY = 0, 0
	c.discX, c.discY = 0, 0
	if !c.active {
		return err
	}
	c.active = false
	if herr := c.send(&protocol.Packet{Type: protocol.HideMouse}); herr != nil && err == nil {
		err = herr
	}
	return err
}

// Position returns the virtual cursor in normalized 0..65535 coordinates.
func (c *Controller) Position() (x, y int32) { return c.cursor.Position() }

// PinnedEdge reports the boundary the virtual cursor is held against.
func (c *Controller) PinnedEdge() input.Edge { return c.cursor.PinnedEdge() }
