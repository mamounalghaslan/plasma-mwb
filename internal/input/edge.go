// internal/input/edge.go
package input

// Edge identifies a boundary of the local desktop.
//
// MWB hands control back to a neighbouring machine when the pointer runs into
// the edge between them. In absolute mode the controlling machine does that
// check itself, because it computes the coordinate it sends. With "Move mouse
// relatively" enabled it only sends deltas and has no idea where our pointer
// ended up, so the controlled machine owns the check. MachineStuff.cs says as
// much: "if Mouse is moving in the controlled machine and this method is called
// by the controlled machine and Setting.Values.MoveMouseRelative".
type Edge int

const (
	EdgeNone Edge = iota
	EdgeLeft
	EdgeRight
	EdgeTop
	EdgeBottom
)

func (e Edge) String() string {
	switch e {
	case EdgeLeft:
		return "left"
	case EdgeRight:
		return "right"
	case EdgeTop:
		return "top"
	case EdgeBottom:
		return "bottom"
	}
	return "none"
}

// JumpPixels matches MWB's JUMP_PIXELS. A switch request places the pointer
// this far inside the far edge of the next machine rather than exactly on it,
// so the machine it just left does not immediately claim it back. The
// direction state machine uses it too, to hand the local pointer back just
// inside the edge it left by.
const JumpPixels = 2

// NearestEdge reports which boundary a normalized entry position sits closest
// to.
//
// This is how the daemon learns where the peer is. MWB keeps a machine matrix
// naming each machine's neighbours; we do not parse it, but every switch to us
// opens with an absolute packet placing the pointer just inside the edge we
// share with the machine that sent it. Observed on 2026-08-27: entry at
// x=65432 of 65535, 103 units from the right boundary and 65432 from the left.
func NearestEdge(x, y int32) Edge {
	x = clamp(x, 0, absMax)
	y = clamp(y, 0, absMax)

	best, edge := x, EdgeLeft
	if d := absMax - x; d < best {
		best, edge = d, EdgeRight
	}
	if y < best {
		best, edge = y, EdgeTop
	}
	if d := absMax - y; d < best {
		edge = EdgeBottom
	}
	return edge
}

// PinnedEdge reports the boundary the cursor is currently held against, or
// EdgeNone if it is somewhere in the middle.
//
// ApplyDelta clamps to exactly 0 or absMax, so a pointer being pushed past a
// boundary lands on the bound precisely. Testing for the exact value rather
// than a tolerance means motion that merely approaches an edge never triggers
// a switch the user did not ask for.
func (c *Cursor) PinnedEdge() Edge {
	switch {
	case c.x <= 0:
		return EdgeLeft
	case c.x >= absMax:
		return EdgeRight
	case c.y <= 0:
		return EdgeTop
	case c.y >= absMax:
		return EdgeBottom
	}
	return EdgeNone
}

// SwitchPoint returns the normalized position to hand to the machine on the
// far side of e: mirrored to the opposite boundary, JumpPixels inside it, with
// the other axis carried over unchanged.
//
// Leaving by our right edge means entering the next machine from its left, so
// the mirroring is what makes the pointer continue in a straight line instead
// of teleporting across that machine's desktop.
func (m Mapper) SwitchPoint(e Edge, x, y int32) (int32, int32) {
	if m.desktop.W <= 0 || m.desktop.H <= 0 {
		return x, y
	}
	jx := int32(JumpPixels * absMax / m.desktop.W)
	jy := int32(JumpPixels * absMax / m.desktop.H)

	switch e {
	case EdgeRight:
		return jx, y
	case EdgeLeft:
		return absMax - jx, y
	case EdgeBottom:
		return x, jy
	case EdgeTop:
		return x, absMax - jy
	}
	return x, y
}
