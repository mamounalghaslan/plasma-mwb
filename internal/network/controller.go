// internal/network/controller.go
package network

import (
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// keyRepeatDelay and keyRepeatInterval are KDE's default key repeat: 600 ms
// before the first repeat, then 25 per second.
const (
	keyRepeatDelay    = 600 * time.Millisecond
	keyRepeatInterval = time.Second / 25
)

// smoothV120PerPixel converts ei smooth scroll, in logical pixels, to v120
// units. Wayland counts 15 px per wheel detent, and a detent is 120 units.
const smoothV120PerPixel = 8

// maxScrollNotches bounds one scroll event. A touchpad reports a few pixels
// per event and a wheel one notch; anything past this (or NaN, or an
// infinity) is not input, and turning it into one packet per notch would
// spin inside the handler's lock. Such an event is dropped.
const maxScrollNotches = 50

// wheelNotch is one Windows wheel detent (WHEEL_DELTA). It is also one notch
// of ei scroll_discrete, which counts 120ths of a notch. ei smooth scroll is
// in pixels instead; see smoothV120PerPixel.
const wheelNotch = 120

// defaultPeerAspect is the width/height ratio assumed for the Windows desktop
// when windows_screen does not give it (Controller.PeerAspect is 0). The
// protocol never says how big the peer's desktop is, and absolute
// coordinates stretch over its full width and height, so a wrong ratio moves
// the pointer faster one way than the other: a 32:9 desktop here drives a
// 16:9 peer at half speed across without any correction. 16:9 is by far the
// most common single Windows display.
const defaultPeerAspect = 16.0 / 9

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
// pointer. Every call is serialised by the caller (the daemon makes them
// inside Handler.Do), so it carries no locking; the key-repeat timer re-enters
// through Do for the same reason.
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
	// PeerAspect is the Windows desktop's width over its height, all its
	// monitors together; 0 means defaultPeerAspect.
	PeerAspect float64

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

	// smoothX/Y accumulate smooth scroll, converted from pixels to 1/120
	// notches; discX/Y accumulate ei high-resolution discrete scroll, already
	// in 1/120 notches. Both are carried until they reach a full notch.
	smoothX, smoothY float64
	discX, discY     int32

	// active is set once anything has been sent for this session, so Leave
	// sends HideMouse once and a repeated Leave sends nothing.
	active bool

	// Do runs the key-repeat timer's callback serialised with every other
	// call on the Controller; the daemon passes Handler.Do. Nil turns key
	// repeat off.
	Do func(func())

	// afterFunc schedules f after d and returns its stop function; nil
	// means time.AfterFunc. Tests substitute a fake clock.
	afterFunc func(d time.Duration, f func()) (stop func() bool)

	// repeatCode is the key being auto-repeated, valid while repeating.
	// repeatGen is bumped on every cancel, so a timer callback that was
	// already waiting for Do when its repeat ended does nothing. repeatStop
	// stops the pending timer.
	repeating  bool
	repeatCode uint16
	repeatGen  uint64
	repeatStop func() bool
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
	c.stopRepeat()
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
	aspect := c.PeerAspect
	if aspect <= 0 {
		aspect = defaultPeerAspect
	}
	sx, sy := c.Mapper.ScaleDeltaAspect(dx, dy, aspect)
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

// Scroll takes ei smooth scroll, in logical pixels, converts it to v120
// units (smoothV120PerPixel), accumulates it per axis and sends one wheel
// packet per full notch. The remainder is carried. An implausible event is
// dropped (see maxScrollNotches).
//
// Whole notches are sent rather than the fractional v120 values Windows
// would also accept: an application that predates high-resolution wheels
// can treat every WM_MOUSEWHEEL as a full notch, and touchpad events are
// small and frequent.
func (c *Controller) Scroll(dx, dy float64) error {
	vx, vy := dx*smoothV120PerPixel, dy*smoothV120PerPixel
	if !plausibleScroll(vx) || !plausibleScroll(vy) {
		slog.Debug("controller: dropping an implausible scroll event", "dx", dx, "dy", dy)
		return nil
	}
	var first error
	for _, ax := range []struct {
		horizontal bool
		acc        *float64
		d          float64
	}{
		{true, &c.smoothX, vx},
		{false, &c.smoothY, vy},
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

// plausibleScroll reports whether v, in v120 units, is a scroll a real
// device could have produced in one event.
func plausibleScroll(v float64) bool {
	return !math.IsNaN(v) && math.Abs(v) <= maxScrollNotches*wheelNotch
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
	if !plausibleScroll(float64(dx)) || !plausibleScroll(float64(dy)) {
		slog.Debug("controller: dropping an implausible discrete scroll event", "dx", dx, "dy", dy)
		return nil
	}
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
	if !pressed {
		delete(c.heldKeys, code)
		if c.repeating && c.repeatCode == code {
			c.stopRepeat()
		}
		return c.emit(keyboard(vk, flags|protocol.LLKHF_UP))
	}
	if c.heldKeys == nil {
		c.heldKeys = make(map[uint16]struct{})
	}
	c.heldKeys[code] = struct{}{}
	// The new key takes over the repeat, as on a local keyboard.
	c.stopRepeat()
	if err := c.emit(keyboard(vk, flags)); err != nil {
		return err
	}
	c.startRepeat(code, vk, flags)
	return nil
}

// isModifierVK reports whether vk is a modifier or lock key, which never
// auto-repeats: Shift, Ctrl, Alt and Win (either side or unsided), Caps Lock
// and Num Lock.
func isModifierVK(vk int32) bool {
	switch vk {
	case 0x10, 0x11, 0x12, // VK_SHIFT, VK_CONTROL, VK_MENU
		0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5, // VK_LSHIFT ... VK_RMENU
		0x5B, 0x5C, // VK_LWIN, VK_RWIN
		0x14, 0x90: // VK_CAPITAL, VK_NUMLOCK
		return true
	}
	return false
}

// startRepeat auto-repeats the key just pressed. Windows does not repeat a
// key-down injected with SendInput, and ei carries no repeats, so without
// this a held key types once; MWB's own controller forwards every repeated
// WM_KEYDOWN instead. The repeat re-sends the key-down after keyRepeatDelay
// and then every keyRepeatInterval until stopRepeat.
func (c *Controller) startRepeat(code uint16, vk, flags int32) {
	if c.Do == nil || isModifierVK(vk) {
		return
	}
	c.repeating = true
	c.repeatCode = code
	c.scheduleRepeat(c.repeatGen, keyRepeatDelay, vk, flags)
}

// scheduleRepeat arms the next repeat of generation gen. The callback runs
// on the timer's goroutine and does its work inside Do, so it is serialised
// with every other call; a cancel in between bumps the generation and the
// callback does nothing.
func (c *Controller) scheduleRepeat(gen uint64, d time.Duration, vk, flags int32) {
	after := c.afterFunc
	if after == nil {
		after = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	do := c.Do
	c.repeatStop = after(d, func() {
		do(func() {
			if !c.repeating || c.repeatGen != gen {
				return
			}
			if err := c.emit(keyboard(vk, flags)); err != nil {
				slog.Debug("controller: key repeat send failed; stopping the repeat", "err", err)
				c.stopRepeat()
				return
			}
			c.scheduleRepeat(gen, keyRepeatInterval, vk, flags)
		})
	})
}

// stopRepeat cancels any key repeat. Safe to call when none is running.
func (c *Controller) stopRepeat() {
	c.repeatGen++
	c.repeating = false
	if c.repeatStop != nil {
		c.repeatStop()
		c.repeatStop = nil
	}
}

// ReleaseHeld stops any key repeat, sends a key-up for every held key and a
// button-up for every held button, at the current cursor position, then
// forgets them. It does not send
// HideMouse: use it when the peer is about to take control back and its own
// cursor must stay visible.
//
// Every release is attempted even if one fails, the held sets are cleared
// regardless, and the first error is returned.
func (c *Controller) ReleaseHeld() error {
	c.stopRepeat()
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
