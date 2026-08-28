// internal/network/focus_test.go
package network

import (
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// focusRecorder captures focus transitions in order.
type focusRecorder struct{ got []bool }

func (f *focusRecorder) sink(v bool) { f.got = append(f.got, v) }

func focusHarness(t *testing.T) (*Handler, *recordingPeer, *focusRecorder) {
	t.Helper()
	h, peer, _ := switchHarness(t)
	rec := &focusRecorder{}
	h.OnFocus = rec.sink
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

	if len(rec.got) != 1 || !rec.got[0] {
		t.Fatalf("focus transitions = %v, want [true]", rec.got)
	}
}

// TestFocusIgnoresSwitchesToOtherMachines: with more than two machines the peer
// broadcasts switches we are not the destination of.
func TestFocusIgnoresSwitchesToOtherMachines(t *testing.T) {
	h, _, rec := focusHarness(t)
	h.HandlePacket(machineSwitched(h.localMachineID() + 1))

	if len(rec.got) != 0 {
		t.Errorf("focus transitions = %v, want none for a switch to another machine", rec.got)
	}
}

// TestFocusArrivesWithInput: input only reaches the active machine, so a mouse
// or key packet means focus even if the announcement was missed.
func TestFocusArrivesWithInput(t *testing.T) {
	h, _, rec := focusHarness(t)
	enter(h, 32768, 30000)

	if len(rec.got) != 1 || !rec.got[0] {
		t.Fatalf("focus transitions = %v, want [true]", rec.got)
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
	if len(rec.got) != 2 || !rec.got[0] || rec.got[1] {
		t.Errorf("focus transitions = %v, want [true false]", rec.got)
	}
}

// TestStragglerPacketsDoNotResurrectFocus: the peer keeps sending for a moment
// after the hand-back. Those must not flip the indicator back on.
func TestStragglerPacketsDoNotResurrectFocus(t *testing.T) {
	h, _, rec := focusHarness(t)
	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)
	push(h, 20, -1, 0) // stragglers arriving during the handoff

	if len(rec.got) != 2 || rec.got[1] {
		t.Errorf("focus transitions = %v, want [true false] with no flicker", rec.got)
	}
}

// TestFocusReturnsAfterTheHandoffWindow: suppression is a brief guard, not a
// latch — coming straight back has to register.
func TestFocusReturnsAfterTheHandoffWindow(t *testing.T) {
	h, _, rec := focusHarness(t)
	enter(h, 65432, 30000)
	push(h, 2000, 1, 0)
	time.Sleep(switchThrottle + 20*time.Millisecond)
	enter(h, 65432, 30000)

	if len(rec.got) != 3 || !rec.got[2] {
		t.Errorf("focus transitions = %v, want [true false true]", rec.got)
	}
}

// TestFocusClearsOnDisconnect: a connection that drops while this machine holds
// focus must not leave the indicator stuck on, and the handler is reused across
// reconnects so the internal flag has to reset too.
func TestFocusClearsOnDisconnect(t *testing.T) {
	h, _, rec := focusHarness(t)
	enter(h, 32768, 30000)
	h.setFocus(false) // what ReceiveLoop does on the way out

	if len(rec.got) != 2 || rec.got[1] {
		t.Fatalf("focus transitions = %v, want [true false]", rec.got)
	}

	enter(h, 32768, 30000) // next connection
	if len(rec.got) != 3 || !rec.got[2] {
		t.Errorf("focus transitions = %v, want a fresh [.. true] after reconnect", rec.got)
	}
}
