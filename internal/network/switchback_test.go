// internal/network/switchback_test.go
package network

import (
	"errors"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// recordingPeer captures what the handler sends back to the peer.
type recordingPeer struct {
	sent []*protocol.Packet
	err  error
}

func (r *recordingPeer) SendPacket(p *protocol.Packet) error {
	cp := *p
	r.sent = append(r.sent, &cp)
	return r.err
}
func (r *recordingPeer) LocalMachineID() uint32 { return 4242 }

func (r *recordingPeer) nextMachine() []*protocol.Packet {
	var out []*protocol.Packet
	for _, p := range r.sent {
		if p.Type == protocol.NextMachine {
			out = append(out, p)
		}
	}
	return out
}

const peerID uint32 = 77

// fakeClock stands in for time.Now so throttle tests need no sleeps.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// useClock freezes h's clock at an arbitrary instant and returns it.
func useClock(h *Handler) *fakeClock {
	c := &fakeClock{t: time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)}
	h.now = c.now
	return c
}

// switchHarness builds a handler on the real 5760x1200 desktop with the peer to
// the right, which is the layout the daemon was measured against.
func switchHarness(t *testing.T) (*Handler, *recordingPeer, *MockInputDevice) {
	t.Helper()
	dev := &MockInputDevice{}
	h := &Handler{Mouse: dev, Keyboard: dev}
	d := display.Rect{X: 0, Y: 0, W: 5760, H: 1200}
	h.SetMapper(input.NewMapper(d, d))
	h.Cursor.Center()
	p := &recordingPeer{}
	h.SetPeer(p)
	return h, p, dev
}

// enter replays the absolute packet that opens every switch to this machine.
// x=65432 is the value the Windows peer actually sent.
func enter(h *Handler, x, y int32) {
	pkt := &protocol.Packet{Type: protocol.Mouse, Src: peerID}
	pkt.Mouse.X, pkt.Mouse.Y = x, y
	pkt.Mouse.DwFlags = protocol.WM_MOUSEMOVE
	h.HandlePacket(pkt)
}

// push replays n relative packets of (dx,dy), in MWB's sign-magnitude encoding.
func push(h *Handler, n int, dx, dy int32) {
	encode := func(d int32) int32 {
		if d < 0 {
			return -protocol.MoveMouseRelative + d
		}
		return protocol.MoveMouseRelative + d
	}
	for i := 0; i < n; i++ {
		pkt := &protocol.Packet{Type: protocol.Mouse, Src: peerID}
		pkt.Mouse.X, pkt.Mouse.Y = encode(dx), encode(dy)
		pkt.Mouse.DwFlags = protocol.WM_MOUSEMOVE
		h.HandlePacket(pkt)
	}
}

// TestPointerReturnsToThePeerAtTheSharedEdge is the user-visible bug: with
// "Move mouse relatively" on, the pointer reached the edge of the Linux desktop
// and stayed there. The peer only sends deltas, so nothing switches unless this
// machine asks for it.
func TestPointerReturnsToThePeerAtTheSharedEdge(t *testing.T) {
	h, peer, _ := switchHarness(t)

	enter(h, 65432, 30000) // arrive from the right, so the peer is to the right
	push(h, 2000, 1, 0)    // walk into the right edge and keep pushing

	got := peer.nextMachine()
	if len(got) == 0 {
		t.Fatal("pointer reached the shared edge but no switch was requested — this is the trap")
	}

	p := got[0]
	if p.Des != peerID {
		t.Errorf("switch addressed to %d, want the controlling machine %d", p.Des, peerID)
	}
	if p.Src != 4242 {
		t.Errorf("switch sent as machine %d, want this daemon's ID 4242", p.Src)
	}
	if p.Mouse.WheelDelta != int32(peerID) {
		t.Errorf("WheelDelta = %d, want the destination machine %d", p.Mouse.WheelDelta, peerID)
	}
	// Leaving by our right edge enters the peer at its left: 2px of 5760.
	if p.Mouse.X != 22 {
		t.Errorf("requested X = %d, want 22 (just inside the peer's left edge)", p.Mouse.X)
	}
	if p.Mouse.Y != 30000 {
		t.Errorf("requested Y = %d, want the pointer's own height 30000", p.Mouse.Y)
	}
}

// TestNoSwitchAtAnEdgeWeDidNotArriveFrom guards the other half of the feel.
// The peer is to the right; running into the left edge to reach a panel must
// not fling the pointer to Windows.
func TestNoSwitchAtAnEdgeWeDidNotArriveFrom(t *testing.T) {
	h, peer, _ := switchHarness(t)

	enter(h, 65432, 30000) // peer is to the right
	push(h, 8000, -1, 0)   // drive all the way into the left edge

	if got := peer.nextMachine(); len(got) != 0 {
		t.Errorf("switched at the left edge (%d requests) but the peer is to the right", len(got))
	}
}

// TestNoSwitchWithoutReachingTheEdge: motion that merely approaches the
// boundary must not switch.
func TestNoSwitchWithoutReachingTheEdge(t *testing.T) {
	h, peer, _ := switchHarness(t)

	enter(h, 32768, 30000)
	push(h, 10, 1, 0)

	if got := peer.nextMachine(); len(got) != 0 {
		t.Errorf("switched mid-desktop (%d requests), want none", len(got))
	}
}

// TestSwitchRequestIsThrottled matches MWB's 100ms guard. A hand resting
// against the edge produces a packet per motion event; re-asking every time
// would flood the link during the switch.
func TestSwitchRequestIsThrottled(t *testing.T) {
	h, peer, _ := switchHarness(t)

	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)

	if got := len(peer.nextMachine()); got != 1 {
		t.Errorf("sent %d switch requests while pinned to the edge, want 1", got)
	}
}

// TestSwitchIsRequestedAgainAfterTheThrottle: the throttle must not latch. If
// the first request is lost, holding at the edge has to ask again.
func TestSwitchIsRequestedAgainAfterTheThrottle(t *testing.T) {
	h, peer, _ := switchHarness(t)
	clk := useClock(h)

	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)
	clk.advance(switchThrottle - 1)
	push(h, 1, 1, 0) // still throttled
	clk.advance(1)
	push(h, 1, 1, 0)

	if got := len(peer.nextMachine()); got != 2 {
		t.Errorf("sent %d switch requests across the throttle window, want 2", got)
	}
}

// TestSwitchSurvivesADeadConnection: the send fails while a connection is going
// down, and that must not take the daemon with it.
func TestSwitchSurvivesADeadConnection(t *testing.T) {
	h, peer, _ := switchHarness(t)
	peer.err = errors.New("write: broken pipe")

	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)
}

// TestNoSwitchWithoutAPeer covers the window between connections, when
// ReceiveLoop has cleared the peer.
func TestNoSwitchWithoutAPeer(t *testing.T) {
	h, _, _ := switchHarness(t)
	h.SetPeer(nil)

	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)
}

// TestSwitchesAtAnyEdgeWhenTheLayoutIsUnknown is the trap the daemon fell into
// on 2026-08-27: it was restarted while the pointer was already on this
// machine, so no absolute entry packet ever arrived and no matrix had been
// received yet. With nothing to go on it refused to switch at all — and the
// only way to earn an entry packet is to leave first, which it could not do.
//
// With no layout information, any edge has to work. An unexpected switch is
// recoverable; being stranded is not.
func TestSwitchesAtAnyEdgeWhenTheLayoutIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dx, dy int32
	}{
		{"right", 1, 0},
		{"left", -1, 0},
		{"up", 0, -1},
		{"down", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, peer, _ := switchHarness(t)
			push(h, 8000, tc.dx, tc.dy)
			if got := peer.nextMachine(); len(got) == 0 {
				t.Errorf("stranded at the %s edge with no layout known", tc.name)
			}
		})
	}
}

// matrixPacket builds the broadcast MWB uses to publish its machine layout:
// the slot index rides in Src, the occupant in the name field, and the layout
// flags on the last slot.
func matrixPacket(slot uint32, name string, last, wraps bool) *protocol.Packet {
	t := protocol.Matrix
	if last && wraps {
		t |= protocol.MatrixSwapFlag
	}
	pkt := &protocol.Packet{Type: t, Src: slot}
	pkt.SetMachineName(name)
	return pkt
}

// sendMatrix publishes a one-row layout of the given machines.
func sendMatrix(h *Handler, wraps bool, names ...string) {
	for i := uint32(1); i <= maxMachines; i++ {
		n := ""
		if int(i) <= len(names) {
			n = names[i-1]
		}
		h.HandlePacket(matrixPacket(i, n, i == maxMachines, wraps))
	}
}

// TestMatrixDecidesWhichEdgeSwitches: once the peer publishes its layout, that
// is what MWB itself uses, so it must override the entry-edge guess. With
// "linux" first and the peer to its right, only the right edge hands over.
func TestMatrixDecidesWhichEdgeSwitches(t *testing.T) {
	h, peer, _ := switchHarness(t)
	h.LocalName = "linux"
	sendMatrix(h, false, "linux", "WINPC")

	push(h, 8000, -1, 0) // into the left edge: nothing is over there
	if got := peer.nextMachine(); len(got) != 0 {
		t.Errorf("switched at the left edge (%d requests) but the layout puts no machine there", len(got))
	}

	push(h, 12000, 1, 0) // into the right edge, where the peer is
	if got := peer.nextMachine(); len(got) == 0 {
		t.Error("did not switch at the right edge, where the layout puts the peer")
	}
}

// TestMatrixOverridesTheEntryGuess: the entry edge is a heuristic, the matrix
// is what MWB actually consults. When they disagree the matrix wins.
func TestMatrixOverridesTheEntryGuess(t *testing.T) {
	h, peer, _ := switchHarness(t)
	h.LocalName = "linux"

	enter(h, 65432, 30000) // entry says the peer is to the right
	sendMatrix(h, false, "WINPC", "linux")
	// ...but the layout puts linux second, so the peer is to its left.

	push(h, 12000, 1, 0)
	if got := peer.nextMachine(); len(got) != 0 {
		t.Errorf("switched right (%d requests); the layout puts the peer to the left", len(got))
	}

	push(h, 20000, -1, 0)
	if got := peer.nextMachine(); len(got) == 0 {
		t.Error("did not switch left, where the layout puts the peer")
	}
}

// TestWrappingMatrixSwitchesAtBothEdges: with the swap flag set the row is a
// loop, so a two-machine layout neighbours itself in both directions.
func TestWrappingMatrixSwitchesAtBothEdges(t *testing.T) {
	for _, tc := range []struct {
		name string
		dx   int32
	}{{"right", 1}, {"left", -1}} {
		t.Run(tc.name, func(t *testing.T) {
			h, peer, _ := switchHarness(t)
			h.LocalName = "linux"
			sendMatrix(h, true, "linux", "WINPC")

			push(h, 12000, tc.dx, 0)
			if got := peer.nextMachine(); len(got) == 0 {
				t.Errorf("did not switch at the %s edge of a wrapping layout", tc.name)
			}
		})
	}
}

// TestMatrixIgnoresVerticalEdgesInAOneRowLayout: nothing sits above or below a
// single row, so the top and bottom edges must stay inert.
func TestMatrixIgnoresVerticalEdgesInAOneRowLayout(t *testing.T) {
	h, peer, _ := switchHarness(t)
	h.LocalName = "linux"
	sendMatrix(h, true, "linux", "WINPC")

	push(h, 8000, 0, -1)
	push(h, 8000, 0, 1)
	if got := peer.nextMachine(); len(got) != 0 {
		t.Errorf("switched vertically (%d requests) in a one-row layout", len(got))
	}
}

// TestPartialMatrixIsNotUsed: the flags only arrive with the last slot, so a
// half-received layout must not be trusted.
func TestPartialMatrixIsNotUsed(t *testing.T) {
	h, peer, _ := switchHarness(t)
	h.LocalName = "linux"
	h.HandlePacket(matrixPacket(1, "linux", false, false))
	h.HandlePacket(matrixPacket(2, "WINPC", false, false))

	push(h, 8000, -1, 0)
	if got := peer.nextMachine(); len(got) == 0 {
		t.Error("a half-received layout suppressed the switch; it must fall back to not stranding the user")
	}
}

// TestUnknownLocalNameFallsBack: if this daemon is not in the layout at all,
// the layout cannot answer for it.
func TestUnknownLocalNameFallsBack(t *testing.T) {
	h, peer, _ := switchHarness(t)
	h.LocalName = "linux"
	sendMatrix(h, false, "someone-else", "WINPC")

	push(h, 8000, -1, 0)
	if got := peer.nextMachine(); len(got) == 0 {
		t.Error("absent from the layout and stranded; want the fallback to allow the switch")
	}
}
