// internal/network/focus_test.go
package network

import (
	"reflect"
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// focusRecorder captures direction transitions in order.
type focusRecorder struct{ got []Direction }

func (f *focusRecorder) sink(d Direction) { f.got = append(f.got, d) }

func (f *focusRecorder) is(want ...Direction) bool { return reflect.DeepEqual(f.got, want) }

func focusHarness(t *testing.T) (*Handler, *recordingPeer, *focusRecorder) {
	t.Helper()
	h, peer, _ := switchHarness(t)
	rec := &focusRecorder{}
	h.OnDirection = rec.sink
	return h, peer, rec
}

func machineSwitched(des uint32) *protocol.Packet {
	return &protocol.Packet{Type: protocol.MachineSwitched, Src: peerID, Des: des}
}

// TestFocusArrivesWithMachineSwitched: the peer announces a switch to the
// machine gaining control (Event.cs sends MachineSwitched to desMachineID), and
// it lands ~3ms ahead of the first mouse packet, so it is the earliest signal
// the daemon gets.
func TestFocusArrivesWithMachineSwitched(t *testing.T) {
	h, _, rec := focusHarness(t)
	h.HandlePacket(machineSwitched(h.localMachineID()))

	if !rec.is(DirRemoteHere) {
		t.Fatalf("direction transitions = %v, want [remote-here]", rec.got)
	}
}

// TestFocusIgnoresSwitchesToOtherMachines: with more than two machines the peer
// broadcasts switches we are not the destination of.
func TestFocusIgnoresSwitchesToOtherMachines(t *testing.T) {
	h, _, rec := focusHarness(t)
	h.HandlePacket(machineSwitched(h.localMachineID() + 1))

	if len(rec.got) != 0 {
		t.Errorf("direction transitions = %v, want none for a switch to another machine", rec.got)
	}
}

// TestFocusArrivesWithInput: input only reaches the active machine, so a mouse
// or key packet means focus even if the announcement was missed.
func TestFocusArrivesWithInput(t *testing.T) {
	h, _, rec := focusHarness(t)
	enter(h, 32768, 30000)

	if !rec.is(DirRemoteHere) {
		t.Fatalf("direction transitions = %v, want [remote-here]", rec.got)
	}
}

// TestFocusIsReportedOnceWhileHeld: the sink is a D-Bus property change, so it
// must fire on transitions, not on every packet.
func TestFocusIsReportedOnceWhileHeld(t *testing.T) {
	h, _, rec := focusHarness(t)
	enter(h, 32768, 30000)
	push(h, 50, 1, 0)

	if len(rec.got) != 1 {
		t.Errorf("focus reported %d times for one uninterrupted session, want 1", len(rec.got))
	}
}

// TestFocusLeavesWhenControlIsHandedBack is the other half of the crossing:
// this daemon initiates the switch away, so it knows the moment it loses focus.
func TestFocusLeavesWhenControlIsHandedBack(t *testing.T) {
	h, peer, rec := focusHarness(t)
	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)

	if len(peer.nextMachine()) == 0 {
		t.Fatal("no switch was requested; this test cannot check focus")
	}
	if !rec.is(DirRemoteHere, DirLocal) {
		t.Errorf("direction transitions = %v, want [remote-here local]", rec.got)
	}
}

// TestStragglerPacketsDoNotResurrectFocus: the peer keeps sending for a moment
// after the hand-back. Those must not flip the indicator back on.
func TestStragglerPacketsDoNotResurrectFocus(t *testing.T) {
	h, _, rec := focusHarness(t)
	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)
	push(h, 20, -1, 0) // stragglers arriving during the handoff

	if !rec.is(DirRemoteHere, DirLocal) {
		t.Errorf("direction transitions = %v, want [remote-here local] with no flicker", rec.got)
	}
}

// TestFocusReturnsAfterTheHandoffWindow: suppression is a brief guard, not a
// latch — coming straight back has to register.
func TestFocusReturnsAfterTheHandoffWindow(t *testing.T) {
	h, _, rec := focusHarness(t)
	clk := useClock(h)
	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)
	clk.advance(switchThrottle - 1)
	enter(h, 65432, 30000) // still inside the window: a straggler
	clk.advance(1)
	enter(h, 65432, 30000)

	if !rec.is(DirRemoteHere, DirLocal, DirRemoteHere) {
		t.Errorf("direction transitions = %v, want [remote-here local remote-here]", rec.got)
	}
}

// TestFocusClearsOnDisconnect: a connection that drops while this machine holds
// focus must not leave the indicator stuck on, and the handler is reused across
// reconnects so the internal flag has to reset too.
func TestFocusClearsOnDisconnect(t *testing.T) {
	h, _, rec := focusHarness(t)
	enter(h, 32768, 30000)
	h.peerLost() // what ReceiveLoop does on the way out

	if !rec.is(DirRemoteHere, DirLocal) {
		t.Fatalf("direction transitions = %v, want [remote-here local]", rec.got)
	}

	enter(h, 32768, 30000) // next connection
	if !rec.is(DirRemoteHere, DirLocal, DirRemoteHere) {
		t.Errorf("direction transitions = %v, want a fresh [.. remote-here] after reconnect", rec.got)
	}
}

// TestHandlerOnDirectionReplacesOnFocus: the handler publishes the three-way
// direction where it used to publish a focus flag, and HasFocus keeps the
// flag's meaning for existing consumers.
func TestHandlerOnDirectionReplacesOnFocus(t *testing.T) {
	h, peer, rec := focusHarness(t)
	if h.HasFocus() {
		t.Fatal("HasFocus before any input")
	}

	enter(h, 65432, 30000)
	if !rec.is(DirRemoteHere) || !h.HasFocus() {
		t.Fatalf("after a Mouse packet: transitions %v, HasFocus %v; want [remote-here], true",
			rec.got, h.HasFocus())
	}

	push(h, 2000, 1, 0)
	if len(peer.nextMachine()) == 0 {
		t.Fatal("no switch was requested; this test cannot check the direction")
	}
	if !rec.is(DirRemoteHere, DirLocal) || h.HasFocus() {
		t.Errorf("after NextMachine: transitions %v, HasFocus %v; want [remote-here local], false",
			rec.got, h.HasFocus())
	}
}
