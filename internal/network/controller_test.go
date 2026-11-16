//go:build linux

// internal/network/controller_test.go
package network

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

const ctlPeerID uint32 = 42

// ctlPeer records every packet a Controller sends. failAt, when > 0, makes the
// n-th SendPacket call (1-based) fail, to check the Controller attempts the
// rest and keeps its state consistent.
type ctlPeer struct {
	sent   []*protocol.Packet
	calls  int
	failAt int
}

func (p *ctlPeer) SendPacket(pkt *protocol.Packet) error {
	p.calls++
	cp := *pkt
	p.sent = append(p.sent, &cp)
	if p.failAt > 0 && p.calls == p.failAt {
		return errors.New("send failed")
	}
	return nil
}
func (p *ctlPeer) LocalMachineID() uint32 { return 7 }

func newController() (*Controller, *ctlPeer) {
	peer := &ctlPeer{}
	c := &Controller{
		Peer:   peer,
		Des:    ctlPeerID,
		Mapper: input.NewMapper(display.Rect{W: 1920, H: 1080}, display.Rect{}),
	}
	return c, peer
}

func mustNil(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEnterSendsAbsoluteMoveAtSwitchPoint(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	if len(peer.sent) != 1 {
		t.Fatalf("sent %d packets, want 1", len(peer.sent))
	}
	p := peer.sent[0]
	if p.Type != protocol.Mouse || p.Mouse.DwFlags != protocol.WM_MOUSEMOVE {
		t.Fatalf("got type %v flags 0x%X, want Mouse/WM_MOUSEMOVE", p.Type, p.Mouse.DwFlags)
	}
	if want := int32(2 * 65535 / 1920); p.Mouse.X != want {
		t.Errorf("X = %d, want %d", p.Mouse.X, want)
	}
	if p.Mouse.Y != 30000 {
		t.Errorf("Y = %d, want 30000", p.Mouse.Y)
	}
	if p.Des != ctlPeerID || p.Src != 7 {
		t.Errorf("Src/Des = %d/%d, want 7/%d", p.Src, p.Des, ctlPeerID)
	}
	if x, y := c.Position(); x != p.Mouse.X || y != 30000 {
		t.Errorf("Position() = (%d, %d), want the entry point", x, y)
	}
}

func TestMotionScalesAndClamps(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	peer.sent = nil

	edge, err := c.Motion(-1920, 0)
	mustNil(t, err)
	if x, _ := c.Position(); x != 0 || edge != input.EdgeLeft {
		t.Fatalf("after -1920: x=%d edge=%v, want 0/left", x, edge)
	}
	edge, err = c.Motion(-10, 0)
	mustNil(t, err)
	if x, _ := c.Position(); x != 0 || edge != input.EdgeLeft {
		t.Fatalf("after further -10: x=%d edge=%v, want 0/left", x, edge)
	}
	if len(peer.sent) != 2 {
		t.Fatalf("sent %d packets, want 2 (a pinned move is still sent)", len(peer.sent))
	}
	if p := peer.sent[1]; p.Mouse.X != 0 || p.Mouse.DwFlags != protocol.WM_MOUSEMOVE {
		t.Errorf("second packet = X %d flags 0x%X", p.Mouse.X, p.Mouse.DwFlags)
	}
	if c.PinnedEdge() != input.EdgeLeft {
		t.Errorf("PinnedEdge() = %v, want left", c.PinnedEdge())
	}
}

// TestSubPixelMotionsSumWithoutLoss is the live KWin case: accelerated deltas
// of 0.5 px must not be rounded to nothing.
func TestSubPixelMotionsSumWithoutLoss(t *testing.T) {
	c, _ := newController()
	mustNil(t, c.Enter(input.EdgeLeft, 65535, 30000))
	x0, _ := c.Position()
	// Enter on EdgeLeft puts us near the right edge; move left so we never clamp.
	for i := 0; i < 100; i++ {
		_, err := c.Motion(-0.5, 0)
		mustNil(t, err)
	}
	x1, _ := c.Position()
	want := 50.0 / 1920 * 65535
	if got := float64(x0 - x1); got < want-1 || got > want+1 {
		t.Errorf("moved %v ABS units, want %v +/- 1", got, want)
	}
}

func TestButtonCarriesPosition(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	px, py := c.Position()
	peer.sent = nil

	mustNil(t, c.Button(uint32(input.BTN_LEFT), true))
	mustNil(t, c.Button(uint32(input.BTN_EXTRA), true))
	mustNil(t, c.Button(uint32(input.BTN_EXTRA), false))
	if len(peer.sent) != 3 {
		t.Fatalf("sent %d, want 3", len(peer.sent))
	}
	if p := peer.sent[0]; p.Mouse.DwFlags != protocol.WM_LBUTTONDOWN || p.Mouse.X != px || p.Mouse.Y != py {
		t.Errorf("left down = %+v", p.Mouse)
	}
	if p := peer.sent[2]; p.Mouse.DwFlags != protocol.WM_XBUTTONUP || p.Mouse.WheelDelta != 2 {
		t.Errorf("extra up = %+v", p.Mouse)
	}
}

func TestButtonTable(t *testing.T) {
	tests := []struct {
		btn        uint16
		down, up   int32
		wheelDelta int32
	}{
		{input.BTN_LEFT, protocol.WM_LBUTTONDOWN, protocol.WM_LBUTTONUP, 0},
		{input.BTN_RIGHT, protocol.WM_RBUTTONDOWN, protocol.WM_RBUTTONUP, 0},
		{input.BTN_MIDDLE, protocol.WM_MBUTTONDOWN, protocol.WM_MBUTTONUP, 0},
		{input.BTN_SIDE, protocol.WM_XBUTTONDOWN, protocol.WM_XBUTTONUP, 1},
		{input.BTN_EXTRA, protocol.WM_XBUTTONDOWN, protocol.WM_XBUTTONUP, 2},
	}
	for _, tt := range tests {
		c, peer := newController()
		mustNil(t, c.Button(uint32(tt.btn), true))
		mustNil(t, c.Button(uint32(tt.btn), false))
		if len(peer.sent) != 2 {
			t.Fatalf("btn 0x%X: sent %d, want 2", tt.btn, len(peer.sent))
		}
		d, u := peer.sent[0].Mouse, peer.sent[1].Mouse
		if d.DwFlags != tt.down || u.DwFlags != tt.up || d.WheelDelta != tt.wheelDelta || u.WheelDelta != tt.wheelDelta {
			t.Errorf("btn 0x%X: down %+v up %+v", tt.btn, d, u)
		}
	}
}

func TestUnknownButtonIsIgnored(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Button(0x115, true)) // BTN_FORWARD
	mustNil(t, c.Button(0x115, false))
	if len(peer.sent) != 0 {
		t.Errorf("sent %d packets for an unmapped button, want 0", len(peer.sent))
	}
}

// TestScrollAccumulatesToANotch: ei smooth scroll is in logical pixels, and
// 15 px is one wheel detent (Wayland's convention), so 8 v120 units a pixel.
func TestScrollAccumulatesToANotch(t *testing.T) {
	c, peer := newController()
	// Positive dy is down in ei; Windows wheel delta is positive away from the
	// user (scroll up), so scrolling down must send a negative delta.
	mustNil(t, c.Scroll(0, 7))
	mustNil(t, c.Scroll(0, 7))
	if len(peer.sent) != 0 {
		t.Fatalf("sent %d packets before 15 px, want 0", len(peer.sent))
	}
	mustNil(t, c.Scroll(0, 2))
	if len(peer.sent) != 1 {
		t.Fatalf("sent %d packets, want 1", len(peer.sent))
	}
	p := peer.sent[0]
	if p.Mouse.DwFlags != protocol.WM_MOUSEWHEEL || p.Mouse.WheelDelta != -120 {
		t.Errorf("got flags 0x%X delta %d, want WM_MOUSEWHEEL/-120", p.Mouse.DwFlags, p.Mouse.WheelDelta)
	}
	if c.smoothY < 7.99 || c.smoothY > 8.01 {
		t.Errorf("remainder = %v v120, want 8 (1 px)", c.smoothY)
	}
}

// TestScroll15PixelsIsOneNotch: one detent's worth of touchpad scroll is one
// WHEEL_DELTA on Windows, not an eighth of one.
func TestScroll15PixelsIsOneNotch(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Scroll(0, -15))
	if len(peer.sent) != 1 || peer.sent[0].Mouse.WheelDelta != 120 {
		t.Fatalf("15 px up sent %d packets, want one +120", len(peer.sent))
	}
	if smoothV120PerPixel != 8 {
		t.Errorf("smoothV120PerPixel = %v, want 8 (15 px per detent)", smoothV120PerPixel)
	}
}

func TestScrollHorizontal(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Scroll(15, 0))
	mustNil(t, c.Scroll(-15, 0))
	if len(peer.sent) != 2 {
		t.Fatalf("sent %d, want 2", len(peer.sent))
	}
	for i, want := range []int32{120, -120} {
		p := peer.sent[i]
		if p.Mouse.DwFlags != protocol.WM_MOUSEHWHEEL || p.Mouse.WheelDelta != want {
			t.Errorf("packet %d = flags 0x%X delta %d, want HWHEEL/%d", i, p.Mouse.DwFlags, p.Mouse.WheelDelta, want)
		}
	}
}

// TestImplausibleScrollIsDropped: a NaN, an infinity or an absurd value must
// never reach the per-notch loop, which runs under the handler's lock.
func TestImplausibleScrollIsDropped(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 1e12, -1e12} {
		c, peer := newController()
		mustNil(t, c.Scroll(0, 7))
		done := make(chan struct{})
		go func() {
			defer close(done)
			mustNil(t, c.Scroll(v, 0))
			mustNil(t, c.Scroll(0, v))
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("Scroll(%v) is still looping", v)
		}
		if len(peer.sent) != 0 {
			t.Errorf("Scroll(%v) sent %d packets, want the event dropped", v, len(peer.sent))
		}
		if c.smoothX != 0 || c.smoothY != 56 {
			t.Errorf("Scroll(%v) changed the remainders to %v, %v", v, c.smoothX, c.smoothY)
		}
	}
	for _, v := range []int32{math.MaxInt32, math.MinInt32} {
		c, peer := newController()
		done := make(chan struct{})
		go func() {
			defer close(done)
			mustNil(t, c.ScrollDiscrete(v, v))
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("ScrollDiscrete(%v) is still looping", v)
		}
		if len(peer.sent) != 0 {
			t.Errorf("ScrollDiscrete(%v) sent %d packets, want the event dropped", v, len(peer.sent))
		}
	}
}

func TestScrollDiscreteImmediate(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.ScrollDiscrete(0, 120))
	if len(peer.sent) != 1 {
		t.Fatalf("sent %d, want 1", len(peer.sent))
	}
	if p := peer.sent[0]; p.Mouse.DwFlags != protocol.WM_MOUSEWHEEL || p.Mouse.WheelDelta != -120 {
		t.Errorf("got flags 0x%X delta %d, want WM_MOUSEWHEEL/-120", p.Mouse.DwFlags, p.Mouse.WheelDelta)
	}
}

// TestScrollDiscreteHighResAccumulates mirrors the real wheel: KWin reports
// +-11 high-resolution units per event, about eleven events per notch.
func TestScrollDiscreteHighResAccumulates(t *testing.T) {
	c, peer := newController()
	for i := 1; i <= 11; i++ {
		mustNil(t, c.ScrollDiscrete(0, -11))
		want := 0
		if i == 11 {
			want = 1
		}
		if len(peer.sent) != want {
			t.Fatalf("after call %d: %d packets, want %d", i, len(peer.sent), want)
		}
	}
	if p := peer.sent[0]; p.Mouse.DwFlags != protocol.WM_MOUSEWHEEL || p.Mouse.WheelDelta != 120 {
		t.Errorf("got flags 0x%X delta %d, want WM_MOUSEWHEEL/+120", p.Mouse.DwFlags, p.Mouse.WheelDelta)
	}
	if c.discY != -1 {
		t.Errorf("remainder = %d, want -1", c.discY)
	}
}

func TestScrollDiscreteMultipleNotchesInOneEvent(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.ScrollDiscrete(0, 250))
	if len(peer.sent) != 2 {
		t.Fatalf("sent %d, want 2", len(peer.sent))
	}
	if c.discY != 10 {
		t.Errorf("remainder = %d, want 10", c.discY)
	}
}

func TestScrollDiscreteHorizontalSign(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.ScrollDiscrete(120, 0))
	if len(peer.sent) != 1 {
		t.Fatalf("sent %d, want 1", len(peer.sent))
	}
	if p := peer.sent[0]; p.Mouse.DwFlags != protocol.WM_MOUSEHWHEEL || p.Mouse.WheelDelta != 120 {
		t.Errorf("got flags 0x%X delta %d, want WM_MOUSEHWHEEL/+120", p.Mouse.DwFlags, p.Mouse.WheelDelta)
	}
}

// TestScrollDiscreteReversalResetsRemainder: ten units of leftover downward
// scroll must not make the first upward notch arrive early.
func TestScrollDiscreteReversalResetsRemainder(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.ScrollDiscrete(0, 100)) // remainder +100
	mustNil(t, c.ScrollDiscrete(0, -30)) // reversal: remainder restarts at -30
	if len(peer.sent) != 0 {
		t.Fatalf("reversal sent %d packets, want 0", len(peer.sent))
	}
	if c.discY != -30 {
		t.Errorf("remainder = %d, want -30", c.discY)
	}
	// The other axis is untouched by a vertical reversal.
	mustNil(t, c.ScrollDiscrete(60, 0))
	mustNil(t, c.ScrollDiscrete(0, 10))
	if c.discX != 60 {
		t.Errorf("x remainder = %d, want 60", c.discX)
	}
}

func TestKeyDownUpFlags(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Key(input.KEY_A, true))
	mustNil(t, c.Key(input.KEY_A, false))
	mustNil(t, c.Key(input.KEY_RIGHTCTRL, true))
	if len(peer.sent) != 3 {
		t.Fatalf("sent %d, want 3", len(peer.sent))
	}
	for i, tt := range []struct{ vk, flags int32 }{
		{0x41, 0},
		{0x41, protocol.LLKHF_UP},
		{0xA3, protocol.LLKHF_EXTENDED},
	} {
		p := peer.sent[i]
		if p.Type != protocol.Keyboard || p.Keyboard.WVk != tt.vk || p.Keyboard.DwFlags != tt.flags {
			t.Errorf("packet %d = type %v vk 0x%X flags 0x%X; want vk 0x%X flags 0x%X",
				i, p.Type, p.Keyboard.WVk, p.Keyboard.DwFlags, tt.vk, tt.flags)
		}
	}
}

func TestUnknownKeyIsDropped(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Key(0x2ff, true))
	if len(peer.sent) != 0 || len(c.heldKeys) != 0 {
		t.Errorf("unknown key: sent %d, held %d, want 0/0", len(peer.sent), len(c.heldKeys))
	}
}

func TestLeaveReleasesHeldThenHidesMouse(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	mustNil(t, c.Key(input.KEY_LEFTSHIFT, true))
	mustNil(t, c.Key(input.KEY_A, true))
	mustNil(t, c.Button(uint32(input.BTN_LEFT), true))
	px, py := c.Position()
	peer.sent = nil

	mustNil(t, c.Leave())
	if len(peer.sent) != 4 {
		t.Fatalf("Leave sent %d packets, want 4 (2 key ups, 1 button up, HideMouse)", len(peer.sent))
	}
	ups := map[int32]bool{}
	var sawButton bool
	for _, p := range peer.sent[:3] {
		switch p.Type {
		case protocol.Keyboard:
			if p.Keyboard.DwFlags&protocol.LLKHF_UP == 0 {
				t.Errorf("key packet is not an up: %+v", p.Keyboard)
			}
			ups[p.Keyboard.WVk] = true
		case protocol.Mouse:
			sawButton = true
			if p.Mouse.DwFlags != protocol.WM_LBUTTONUP || p.Mouse.X != px || p.Mouse.Y != py {
				t.Errorf("button up = %+v, want WM_LBUTTONUP at (%d,%d)", p.Mouse, px, py)
			}
		default:
			t.Errorf("unexpected packet type %v before HideMouse", p.Type)
		}
	}
	if !ups[0xA0] || !ups[0x41] || !sawButton {
		t.Errorf("missing releases: key ups %v, button up %v", ups, sawButton)
	}
	last := peer.sent[3]
	if last.Type != protocol.HideMouse || last.Des != ctlPeerID {
		t.Errorf("last packet = type %v des %d, want HideMouse/%d", last.Type, last.Des, ctlPeerID)
	}

	peer.sent = nil
	mustNil(t, c.Leave())
	if len(peer.sent) != 0 {
		t.Errorf("second Leave sent %d packets, want 0", len(peer.sent))
	}
}

func TestReleaseHeldSendsKeyAndButtonUpsWithoutHideMouse(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	mustNil(t, c.Key(input.KEY_RIGHTCTRL, true))
	mustNil(t, c.Button(uint32(input.BTN_SIDE), true))
	peer.sent = nil

	mustNil(t, c.ReleaseHeld())
	if len(peer.sent) != 2 {
		t.Fatalf("ReleaseHeld sent %d, want 2", len(peer.sent))
	}
	for _, p := range peer.sent {
		switch p.Type {
		case protocol.Keyboard:
			if p.Keyboard.WVk != 0xA3 || p.Keyboard.DwFlags != protocol.LLKHF_UP|protocol.LLKHF_EXTENDED {
				t.Errorf("key up = %+v", p.Keyboard)
			}
		case protocol.Mouse:
			if p.Mouse.DwFlags != protocol.WM_XBUTTONUP || p.Mouse.WheelDelta != 1 {
				t.Errorf("button up = %+v", p.Mouse)
			}
		default:
			t.Errorf("unexpected type %v (HideMouse must not be sent)", p.Type)
		}
	}
	peer.sent = nil
	mustNil(t, c.ReleaseHeld())
	if len(peer.sent) != 0 {
		t.Errorf("second ReleaseHeld sent %d, want 0", len(peer.sent))
	}
}

// TestUnmatchedButtonUpIsForwardedAndNotHeld covers capture starting mid-drag.
func TestUnmatchedButtonUpIsForwardedAndNotHeld(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Button(uint32(input.BTN_LEFT), false))
	if len(peer.sent) != 1 || peer.sent[0].Mouse.DwFlags != protocol.WM_LBUTTONUP {
		t.Fatalf("unmatched up not forwarded: %+v", peer.sent)
	}
	if len(c.heldButtons) != 0 {
		t.Errorf("held buttons = %v, want none", c.heldButtons)
	}
}

func TestEnterStartsASessionClean(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Key(input.KEY_A, true))
	mustNil(t, c.Button(uint32(input.BTN_LEFT), true))
	mustNil(t, c.ScrollDiscrete(0, 50))
	mustNil(t, c.Scroll(0, 50))
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	if len(c.heldKeys) != 0 || len(c.heldButtons) != 0 || c.discY != 0 || c.smoothY != 0 {
		t.Errorf("Enter left state behind: keys %v buttons %v disc %d smooth %v",
			c.heldKeys, c.heldButtons, c.discY, c.smoothY)
	}
	peer.sent = nil
	mustNil(t, c.Leave())
	if len(peer.sent) != 1 || peer.sent[0].Type != protocol.HideMouse {
		t.Errorf("Leave after a clean Enter sent %d packets, want just HideMouse", len(peer.sent))
	}
}

func TestLeaveResetsWheelRemainders(t *testing.T) {
	c, _ := newController()
	mustNil(t, c.ScrollDiscrete(50, 50))
	mustNil(t, c.Scroll(50, 50))
	mustNil(t, c.Leave())
	if c.discX != 0 || c.discY != 0 || c.smoothX != 0 || c.smoothY != 0 {
		t.Errorf("remainders survive Leave: %d %d %v %v", c.discX, c.discY, c.smoothX, c.smoothY)
	}
}

// TestLeaveClearsStateEvenWhenSendFails: a dead connection must not leave the
// controller believing keys are still down, and every packet is still tried.
func TestLeaveClearsStateEvenWhenSendFails(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Key(input.KEY_LEFTSHIFT, true))
	mustNil(t, c.Key(input.KEY_A, true))
	mustNil(t, c.Button(uint32(input.BTN_LEFT), true))
	peer.sent, peer.calls = nil, 0
	peer.failAt = 1 // the first release fails

	if err := c.Leave(); err == nil {
		t.Fatal("Leave returned nil, want the send error")
	}
	if len(peer.sent) != 4 {
		t.Errorf("Leave attempted %d packets, want all 4", len(peer.sent))
	}
	if len(c.heldKeys) != 0 || len(c.heldButtons) != 0 {
		t.Errorf("held state not cleared: %v %v", c.heldKeys, c.heldButtons)
	}
	peer.sent = nil
	peer.failAt = 0
	mustNil(t, c.Leave())
	if len(peer.sent) != 0 {
		t.Errorf("second Leave sent %d, want 0", len(peer.sent))
	}
}

func TestSendErrorIsReturned(t *testing.T) {
	c, peer := newController()
	peer.failAt = 1
	if err := c.Enter(input.EdgeRight, 0, 30000); err == nil {
		t.Error("Enter swallowed the send error")
	}
	peer.failAt = 2
	if _, err := c.Motion(1, 1); err == nil {
		t.Error("Motion swallowed the send error")
	}
	// The cursor still advanced, so Position keeps matching what we meant.
	if x, _ := c.Position(); x == 0 {
		t.Error("cursor not updated")
	}
}

func TestPacketsAre32Bytes(t *testing.T) {
	c, peer := newController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	_, err := c.Motion(3, 3)
	mustNil(t, err)
	mustNil(t, c.Button(uint32(input.BTN_LEFT), true))
	mustNil(t, c.ScrollDiscrete(0, 120))
	mustNil(t, c.Key(input.KEY_A, true))
	mustNil(t, c.Leave())

	seen := map[protocol.PackageType]bool{}
	for _, p := range peer.sent {
		seen[p.Type] = true
		if n := len(p.Marshal()); n != 32 {
			t.Errorf("type %v marshals to %d bytes, want 32", p.Type, n)
		}
	}
	for _, ty := range []protocol.PackageType{protocol.Mouse, protocol.Keyboard, protocol.HideMouse} {
		if !seen[ty] {
			t.Errorf("no %v packet emitted", ty)
		}
	}
}

// fakeRepeatTimer is one timer the Controller scheduled.
type fakeRepeatTimer struct {
	d       time.Duration
	f       func()
	stopped bool
	fired   bool
}

// fakeRepeatClock stands in for time.AfterFunc so key-repeat tests need no
// sleeps. Firing a timer runs its callback on the test's goroutine.
type fakeRepeatClock struct{ timers []*fakeRepeatTimer }

func (c *fakeRepeatClock) after(d time.Duration, f func()) func() bool {
	t := &fakeRepeatTimer{d: d, f: f}
	c.timers = append(c.timers, t)
	return func() bool {
		live := !t.stopped && !t.fired
		t.stopped = true
		return live
	}
}

// live returns the timers neither stopped nor fired.
func (c *fakeRepeatClock) live() []*fakeRepeatTimer {
	var out []*fakeRepeatTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired {
			out = append(out, t)
		}
	}
	return out
}

// fireLive fires the one live timer, failing unless it waits want.
func (c *fakeRepeatClock) fireLive(t *testing.T, want time.Duration) {
	t.Helper()
	l := c.live()
	if len(l) != 1 {
		t.Fatalf("%d live repeat timers, want 1", len(l))
	}
	if l[0].d != want {
		t.Fatalf("repeat timer waits %v, want %v", l[0].d, want)
	}
	l[0].fired = true
	l[0].f()
}

// repeatController is newController with key repeat wired to a fake clock.
// Do counts how often the timer went through the serialising seam.
func repeatController() (*Controller, *ctlPeer, *fakeRepeatClock, *int) {
	c, peer := newController()
	clk := &fakeRepeatClock{}
	dos := 0
	c.Do = func(f func()) { dos++; f() }
	c.afterFunc = clk.after
	return c, peer, clk, &dos
}

// keyDowns returns the vk of every key-down packet sent.
func keyDowns(sent []*protocol.Packet) []int32 {
	var out []int32
	for _, p := range sent {
		if p.Type == protocol.Keyboard && p.Keyboard.DwFlags&protocol.LLKHF_UP == 0 {
			out = append(out, p.Keyboard.WVk)
		}
	}
	return out
}

func TestHeldKeyRepeatsAfterDelayThenAtRate(t *testing.T) {
	c, peer, clk, dos := repeatController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	mustNil(t, c.Key(input.KEY_BACKSPACE, true))
	peer.sent = nil

	clk.fireLive(t, keyRepeatDelay)
	clk.fireLive(t, keyRepeatInterval)
	clk.fireLive(t, keyRepeatInterval)

	if got := keyDowns(peer.sent); len(got) != 3 || got[0] != 0x08 || got[2] != 0x08 {
		t.Fatalf("repeated key-downs = %v, want three of VK_BACK", got)
	}
	if *dos != 3 {
		t.Errorf("repeat ran through Do %d times, want 3", *dos)
	}
	if len(clk.live()) != 1 {
		t.Errorf("%d live timers after three repeats, want the next one", len(clk.live()))
	}
	if keyRepeatInterval != 40*time.Millisecond || keyRepeatDelay != 600*time.Millisecond {
		t.Errorf("repeat = %v delay, %v interval; want KDE's 600 ms and 25 Hz", keyRepeatDelay, keyRepeatInterval)
	}
}

func TestKeyUpCancelsRepeat(t *testing.T) {
	c, peer, clk, _ := repeatController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	mustNil(t, c.Key(input.KEY_A, true))
	pending := clk.live()
	mustNil(t, c.Key(input.KEY_A, false))
	if len(clk.live()) != 0 {
		t.Fatalf("%d live repeat timers after the key-up", len(clk.live()))
	}
	// A callback already on its way when the key went up sends nothing.
	peer.sent = nil
	pending[0].f()
	if len(peer.sent) != 0 {
		t.Errorf("a stale repeat sent %d packets", len(peer.sent))
	}
}

func TestOtherKeyUpKeepsRepeat(t *testing.T) {
	c, _, clk, _ := repeatController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	mustNil(t, c.Key(input.KEY_B, true))
	mustNil(t, c.Key(input.KEY_A, true)) // A takes over
	mustNil(t, c.Key(input.KEY_B, false))
	if len(clk.live()) != 1 {
		t.Fatalf("%d live repeat timers, want A's", len(clk.live()))
	}
}

func TestNewKeyTakesOverRepeat(t *testing.T) {
	c, peer, clk, _ := repeatController()
	mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
	mustNil(t, c.Key(input.KEY_A, true))
	mustNil(t, c.Key(input.KEY_B, true))
	peer.sent = nil
	clk.fireLive(t, keyRepeatDelay)
	if got := keyDowns(peer.sent); len(got) != 1 || got[0] != 0x42 {
		t.Errorf("repeated = %v, want B (0x42) only", got)
	}
}

func TestLeaveAndReleaseHeldCancelRepeat(t *testing.T) {
	for name, end := range map[string]func(*Controller) error{
		"leave":        (*Controller).Leave,
		"release held": (*Controller).ReleaseHeld,
	} {
		c, peer, clk, _ := repeatController()
		mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
		mustNil(t, c.Key(input.KEY_A, true))
		pending := clk.live()
		mustNil(t, end(c))
		if len(clk.live()) != 0 {
			t.Errorf("%s: %d live repeat timers", name, len(clk.live()))
		}
		peer.sent = nil
		pending[0].f()
		if len(peer.sent) != 0 {
			t.Errorf("%s: a stale repeat sent %d packets", name, len(peer.sent))
		}
	}
}

func TestModifiersNeverRepeat(t *testing.T) {
	for _, code := range []uint16{
		input.KEY_LEFTSHIFT, input.KEY_RIGHTSHIFT, input.KEY_LEFTCTRL, input.KEY_RIGHTCTRL,
		input.KEY_LEFTALT, input.KEY_RIGHTALT, input.KEY_LEFTMETA, input.KEY_RIGHTMETA,
		input.KEY_CAPSLOCK, input.KEY_NUMLOCK,
	} {
		c, _, clk, _ := repeatController()
		mustNil(t, c.Enter(input.EdgeRight, 0, 30000))
		mustNil(t, c.Key(input.KEY_A, true))
		mustNil(t, c.Key(code, true))
		if len(clk.live()) != 0 {
			t.Errorf("key %d: %d live repeat timers, want none", code, len(clk.live()))
		}
	}
}

func TestNoRepeatWithoutDo(t *testing.T) {
	c, peer := newController()
	clk := &fakeRepeatClock{}
	c.afterFunc = clk.after
	mustNil(t, c.Key(input.KEY_A, true))
	if len(clk.timers) != 0 || len(peer.sent) != 1 {
		t.Errorf("scheduled %d timers without a Do seam", len(clk.timers))
	}
}

// A 32:9 zone drives the (assumed 16:9) peer at the same on-screen speed in
// both axes: crossing the peer's full width takes 16/9 of the pixels it takes
// to cross its full height.
func TestMotionFromAWideZoneKeepsBothAxesAtOneSpeed(t *testing.T) {
	c, _ := newController()
	c.Mapper = input.NewMapper(display.Rect{W: 5120, H: 1440}, display.Rect{})
	mustNil(t, c.Enter(input.EdgeRight, 0, 0))
	x0, y0 := c.Position()
	_, err := c.Motion(1000, 0)
	mustNil(t, err)
	_, err = c.Motion(0, 1000)
	mustNil(t, err)
	x1, y1 := c.Position()
	dx, dy := float64(x1-x0), float64(y1-y0) // ABS units moved per axis
	// On the peer, distance = units/absMax * (width or height); width is
	// 16/9 of height, so equal distance means dx*16/9 == dy.
	if got := dx * 16 / 9; got < dy-2 || got > dy+2 {
		t.Errorf("1000 px: x moved %v units (%v in height terms), y moved %v; want equal", dx, got, dy)
	}
}

// The Windows screen's shape can be set (windows_screen). Two monitors side by
// side, 2560x1440 and 1920x1200, make a 4480x1440 desktop: absolute
// coordinates span all of it, so 1000 px must cover the same distance there
// across as down.
func TestMotionUsesTheConfiguredPeerAspect(t *testing.T) {
	c, _ := newController()
	c.Mapper = input.NewMapper(display.Rect{W: 5120, H: 1440}, display.Rect{})
	c.PeerAspect = 4480.0 / 1440
	mustNil(t, c.Enter(input.EdgeRight, 0, 0))
	x0, y0 := c.Position()
	_, err := c.Motion(1000, 0)
	mustNil(t, err)
	_, err = c.Motion(0, 1000)
	mustNil(t, err)
	x1, y1 := c.Position()
	dx, dy := float64(x1-x0), float64(y1-y0)
	if got := dx * 4480 / 1440; got < dy-2 || got > dy+2 {
		t.Errorf("1000 px: x moved %v units (%v in height terms), y moved %v; want equal", dx, got, dy)
	}
}
