// internal/network/matrix.go
package network

import (
	"strings"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// maxMachines matches MWB's MAX_MACHINE.
const maxMachines = 4

// machineMatrix is MWB's layout of which machine sits next to which.
//
// Each peer broadcasts it one slot per packet: the packet type carries the
// Matrix bit, Src holds the slot index (1..maxMachines rather than a machine
// ID, which is why these packets look nonsensical if read as ordinary traffic),
// and the machine name field holds the occupant. The flags ride on the last
// slot's packet. See MachineStuff.UpdateMachineMatrix.
//
// This is what tells the daemon which desktop edge it shares with which
// machine. Without it the only clue is where the pointer entered, which is
// unavailable until the peer switches to us at least once.
type machineMatrix struct {
	names  [maxMachines]string
	circle bool
	oneRow bool
	known  bool
}

// update folds one Matrix packet into the layout. It reports whether this
// packet completed the set, which is when the flags become valid.
func (m *machineMatrix) update(pkt *protocol.Packet) bool {
	slot := pkt.Src
	if slot < 1 || slot > maxMachines {
		return false
	}
	m.names[slot-1] = strings.TrimSpace(pkt.MachineName())

	if slot != maxMachines {
		return false
	}
	m.circle = pkt.Type&protocol.MatrixSwapFlag == protocol.MatrixSwapFlag
	m.oneRow = pkt.Type&protocol.MatrixTwoRowFlag != protocol.MatrixTwoRowFlag
	m.known = true
	return true
}

// slotOf returns the index of name, or -1.
func (m *machineMatrix) slotOf(name string) int {
	for i, n := range m.names {
		if n != "" && strings.EqualFold(n, strings.TrimSpace(name)) {
			return i
		}
	}
	return -1
}

// rightOf returns the machine to the right of name, mirroring MoveRight's
// one-row walk: the next occupied slot, wrapping to the front only when the
// layout is circular.
func (m *machineMatrix) rightOf(name string) string {
	i := m.slotOf(name)
	if i < 0 {
		return ""
	}
	for j := i + 1; j < maxMachines; j++ {
		if m.names[j] != "" {
			return m.names[j]
		}
	}
	if m.circle {
		for j := 0; j < i; j++ {
			if m.names[j] != "" {
				return m.names[j]
			}
		}
	}
	return ""
}

// leftOf is rightOf walked the other way, mirroring MoveLeft.
func (m *machineMatrix) leftOf(name string) string {
	i := m.slotOf(name)
	if i < 0 {
		return ""
	}
	for j := i - 1; j >= 0; j-- {
		if m.names[j] != "" {
			return m.names[j]
		}
	}
	if m.circle {
		for j := maxMachines - 1; j > i; j-- {
			if m.names[j] != "" {
				return m.names[j]
			}
		}
	}
	return ""
}

// edgeTowards reports which of self's edges leads to peer, or EdgeNone.
//
// A neighbour reached without wrapping wins over one reached by wrapping: two
// machines in a wrapping row are each other's neighbour on both sides, and
// only the direct side is the one the user placed them on. Like switchesAt,
// it answers only for a usable layout that names self.
func (m *machineMatrix) edgeTowards(self, peer string) input.Edge {
	if !m.usable() || peer == "" {
		return input.EdgeNone
	}
	i := m.slotOf(self)
	if i < 0 {
		return input.EdgeNone
	}
	is := func(j int) bool { return strings.EqualFold(m.names[j], strings.TrimSpace(peer)) }
	next := func(from, step int) int { // first occupied slot from 'from' on, or -1
		for j := from; j >= 0 && j < maxMachines; j += step {
			if m.names[j] != "" {
				return j
			}
		}
		return -1
	}
	if j := next(i+1, 1); j >= 0 && is(j) {
		return input.EdgeRight
	}
	if j := next(i-1, -1); j >= 0 && is(j) {
		return input.EdgeLeft
	}
	if m.circle {
		if strings.EqualFold(m.rightOf(self), strings.TrimSpace(peer)) {
			return input.EdgeRight
		}
		if strings.EqualFold(m.leftOf(self), strings.TrimSpace(peer)) {
			return input.EdgeLeft
		}
	}
	return input.EdgeNone
}

// usable reports whether the layout can answer neighbour questions. Two-row
// layouts are left to the entry-edge fallback: they put neighbours above and
// below as well, and this daemon has never seen one to verify against.
func (m *machineMatrix) usable() bool { return m.known && m.oneRow }
