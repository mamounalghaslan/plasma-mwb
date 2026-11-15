// internal/network/serial_test.go
package network

import (
	"sync"
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// TestDoSerialisesWithHandlePacket: the daemon runs the direction machine from
// its capture goroutine through Do, so Do and HandlePacket must never overlap.
// The race detector turns any overlap on the shared counter into a failure.
func TestDoSerialisesWithHandlePacket(t *testing.T) {
	h := &Handler{}
	n := 0
	h.OnMatrix = func() { n++ } // runs inside HandlePacket
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			sendMatrix(h, false, "linux", "WINPC")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			h.Do(func() { n++ })
		}
	}()
	wg.Wait()
	if n != 400 {
		t.Fatalf("n = %d, want 400", n)
	}
}

// TestDoDoesNotAllocate: every captured motion event goes through Do, so the
// funnel itself must not add an allocation per event.
func TestDoDoesNotAllocate(t *testing.T) {
	h := &Handler{}
	x := 0
	allocs := testing.AllocsPerRun(100, func() {
		h.Do(func() { x++ })
	})
	if allocs != 0 {
		t.Fatalf("Do allocated %v times per call, want 0", allocs)
	}
}

// TestOnMatrixFiresWhenTheLayoutCompletes: the daemon waits for the layout
// before picking a capture edge, so it needs to hear when one lands, and only
// once per complete set.
func TestOnMatrixFiresWhenTheLayoutCompletes(t *testing.T) {
	h := &Handler{}
	calls := 0
	h.OnMatrix = func() { calls++ }
	h.HandlePacket(matrixPacket(1, "linux", false, false))
	if calls != 0 {
		t.Fatalf("OnMatrix fired on a partial layout")
	}
	sendMatrix(h, false, "linux", "WINPC")
	if calls != 1 {
		t.Fatalf("OnMatrix fired %d times for one complete layout, want 1", calls)
	}
}

func TestEdgeTowards(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wraps bool
		names []string
		self  string
		peer  string
		want  input.Edge
	}{
		{"peer to the right", false, []string{"linux", "WINPC"}, "linux", "WINPC", input.EdgeRight},
		{"peer to the left", false, []string{"WINPC", "linux"}, "linux", "WINPC", input.EdgeLeft},
		{"names compare without case", false, []string{"Linux", "winpc"}, "linux", "WINPC", input.EdgeRight},
		{"gap between", false, []string{"linux", "", "WINPC"}, "linux", "WINPC", input.EdgeRight},
		{"not adjacent", false, []string{"linux", "other", "WINPC"}, "linux", "WINPC", input.EdgeNone},
		{"peer absent", false, []string{"linux", "other"}, "linux", "WINPC", input.EdgeNone},
		{"self absent", false, []string{"other", "WINPC"}, "linux", "WINPC", input.EdgeNone},
		// Two machines in a wrapping row neighbour each other both ways; the
		// direct neighbour is the edge the user actually laid out.
		{"wrap prefers the direct side", true, []string{"linux", "WINPC"}, "linux", "WINPC", input.EdgeRight},
		{"wrap prefers the direct side, left", true, []string{"WINPC", "linux"}, "linux", "WINPC", input.EdgeLeft},
		{"only by wrapping", true, []string{"WINPC", "other", "linux"}, "linux", "WINPC", input.EdgeRight},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{}
			sendMatrix(h, tc.wraps, tc.names...)
			var got input.Edge
			h.Do(func() { got = h.EdgeTowards(tc.self, tc.peer) })
			if got != tc.want {
				t.Errorf("EdgeTowards = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEdgeTowardsWithoutALayout(t *testing.T) {
	h := &Handler{}
	if got := h.EdgeTowards("linux", "WINPC"); got != input.EdgeNone {
		t.Errorf("EdgeTowards = %v with no layout, want none", got)
	}
	// A two-row layout is not trusted (see machineMatrix.usable).
	for i := uint32(1); i <= maxMachines; i++ {
		pkt := matrixPacket(i, []string{"linux", "WINPC", "", ""}[i-1], false, false)
		if i == maxMachines {
			pkt.Type |= protocol.MatrixTwoRowFlag
		}
		h.HandlePacket(pkt)
	}
	if got := h.EdgeTowards("linux", "WINPC"); got != input.EdgeNone {
		t.Errorf("EdgeTowards = %v for a two-row layout, want none", got)
	}
}
