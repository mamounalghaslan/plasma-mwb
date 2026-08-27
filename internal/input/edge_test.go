// internal/input/edge_test.go
package input

import (
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/display"
)

// TestNearestEdgeFindsTheSharedBoundary uses the real entry coordinates the
// Windows peer sent on 2026-08-27. Both crossings arrived at x=65432, 103 units
// from the right boundary — the peer sits to our right, so that is the edge the
// pointer has to leave by to get back.
func TestNearestEdgeFindsTheSharedBoundary(t *testing.T) {
	cases := []struct {
		x, y int32
		want Edge
	}{
		{65432, 7154, EdgeRight},  // observed entry
		{65432, 29545, EdgeRight}, // observed entry
		{103, 30000, EdgeLeft},
		{30000, 103, EdgeTop},
		{30000, 65432, EdgeBottom},
		{32768, 32768, EdgeRight}, // absMax is odd, so the midpoint is 32767.5
		{32767, 32767, EdgeLeft},  // one unit the other side of it; ties resolve to left
	}
	for _, c := range cases {
		if got := NearestEdge(c.x, c.y); got != c.want {
			t.Errorf("NearestEdge(%d,%d) = %v, want %v", c.x, c.y, got, c.want)
		}
	}
}

// TestPinnedEdgeOnlyFiresAtTheBoundary is the guard against switching by
// accident. Moving near an edge to reach a panel or a window control must not
// hand the pointer to the other machine; only running into the edge does.
func TestPinnedEdgeOnlyFiresAtTheBoundary(t *testing.T) {
	var c Cursor

	c.Set(65000, 32768)
	if got := c.PinnedEdge(); got != EdgeNone {
		t.Errorf("PinnedEdge near the right edge = %v, want none", got)
	}

	c.Set(absMax, 32768)
	if got := c.PinnedEdge(); got != EdgeRight {
		t.Errorf("PinnedEdge at the right edge = %v, want right", got)
	}

	c.Set(0, 32768)
	if got := c.PinnedEdge(); got != EdgeLeft {
		t.Errorf("PinnedEdge at the left edge = %v, want left", got)
	}

	c.Set(32768, 0)
	if got := c.PinnedEdge(); got != EdgeTop {
		t.Errorf("PinnedEdge at the top = %v, want top", got)
	}

	c.Set(32768, absMax)
	if got := c.PinnedEdge(); got != EdgeBottom {
		t.Errorf("PinnedEdge at the bottom = %v, want bottom", got)
	}
}

// TestPinnedEdgeReachedByPushing asserts the two halves fit together: relative
// motion driven into a boundary clamps exactly onto it, which is what makes
// exact-value edge detection work instead of needing a tolerance.
func TestPinnedEdgeReachedByPushing(t *testing.T) {
	d := display.Rect{X: 0, Y: 0, W: 5760, H: 1200}
	m := NewMapper(d, d)

	var c Cursor
	c.Set(65000, 32768)
	if c.PinnedEdge() != EdgeNone {
		t.Fatal("cursor started pinned")
	}
	for i := 0; i < 100; i++ {
		c.ApplyDelta(m.ScaleDelta(1, 0))
	}
	if got := c.PinnedEdge(); got != EdgeRight {
		t.Errorf("after pushing right the cursor is %v, want pinned to the right edge", got)
	}
}

// TestSwitchPointMirrorsToTheFarEdge: leaving by our right edge must enter the
// next machine at its left, or the pointer jumps across that desktop instead of
// continuing in a straight line.
func TestSwitchPointMirrorsToTheFarEdge(t *testing.T) {
	d := display.Rect{X: 0, Y: 0, W: 5760, H: 1200}
	m := NewMapper(d, d)

	// 2px of 5760 normalizes to 22 units; of 1200, to 109.
	if x, y := m.SwitchPoint(EdgeRight, absMax, 40000); x != 22 || y != 40000 {
		t.Errorf("SwitchPoint(right) = (%d,%d), want (22,40000)", x, y)
	}
	if x, y := m.SwitchPoint(EdgeLeft, 0, 40000); x != absMax-22 || y != 40000 {
		t.Errorf("SwitchPoint(left) = (%d,%d), want (%d,40000)", x, y, absMax-22)
	}
	if x, y := m.SwitchPoint(EdgeBottom, 40000, absMax); x != 40000 || y != 109 {
		t.Errorf("SwitchPoint(bottom) = (%d,%d), want (40000,109)", x, y)
	}
	if x, y := m.SwitchPoint(EdgeTop, 40000, 0); x != 40000 || y != absMax-109 {
		t.Errorf("SwitchPoint(top) = (%d,%d), want (40000,%d)", x, y, absMax-109)
	}
}

// TestSwitchPointOnZeroDesktopIsSafe: a failed display detect must not divide
// by zero on the switch path.
func TestSwitchPointOnZeroDesktopIsSafe(t *testing.T) {
	m := NewMapper(display.Rect{}, display.Rect{})
	if x, y := m.SwitchPoint(EdgeRight, 123, 456); x != 123 || y != 456 {
		t.Errorf("SwitchPoint on a zero desktop = (%d,%d), want the input back", x, y)
	}
}
