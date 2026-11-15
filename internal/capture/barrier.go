// internal/capture/barrier.go
package capture

import (
	"errors"
	"fmt"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"
)

// BarrierFor places a barrier on the given outer edge of the zone that owns
// that edge.
//
// With several zones it picks the zone whose edge is the extreme (right-most
// for EdgeRight, and so on). If more than one zone reaches that extreme, the
// edge is shared and BarrierFor returns ErrNoOuterEdge: the portal wants a
// barrier spanning one whole zone edge, and guessing which output the user
// meant would put the switch on the wrong monitor. The caller reports it.
//
// The coordinates follow the portal's rules: barriers sit on the top or left
// side of their pixels and their ends are inclusive. So the right edge of a
// zone at (x, y, w, h) is (x+w, y) to (x+w, y+h-1), where x+w is the first
// column outside the zone; a barrier at x+w-1 is rejected as "not on any
// screen edge".
func BarrierFor(zones []Zone, edge input.Edge, id uint32) (Barrier, error) {
	if id == 0 {
		return Barrier{}, errors.New("capture: barrier id 0 is reserved for 'unknown barrier'")
	}
	if len(zones) == 0 {
		return Barrier{}, errors.New("capture: no zones to place a barrier on")
	}
	if edge < input.EdgeLeft || edge > input.EdgeBottom {
		return Barrier{}, fmt.Errorf("capture: cannot place a barrier on edge %q", edge)
	}

	// pos orders zones so the one owning the requested edge compares largest:
	// left and top negate the coordinate because their extreme is the minimum.
	pos := func(z Zone) int64 {
		switch edge {
		case input.EdgeLeft:
			return -int64(z.X)
		case input.EdgeTop:
			return -int64(z.Y)
		case input.EdgeRight:
			return int64(z.X) + int64(z.W)
		}
		return int64(z.Y) + int64(z.H) // bottom
	}

	best, ties := -1, 0
	for i, z := range zones {
		if z.W == 0 || z.H == 0 {
			return Barrier{}, fmt.Errorf("capture: zone %d is empty (%dx%d)", i, z.W, z.H)
		}
		switch {
		case best < 0 || pos(z) > pos(zones[best]):
			best, ties = i, 1
		case pos(z) == pos(zones[best]):
			ties++
		}
	}
	if ties > 1 {
		return Barrier{}, fmt.Errorf("%w: %d outputs reach the %s edge", ErrNoOuterEdge, ties, edge)
	}

	z := zones[best]
	right := z.X + int32(z.W)
	bottom := z.Y + int32(z.H)
	b := Barrier{ID: id}
	switch edge {
	case input.EdgeLeft:
		b.X1, b.Y1, b.X2, b.Y2 = z.X, z.Y, z.X, bottom-1
	case input.EdgeRight:
		b.X1, b.Y1, b.X2, b.Y2 = right, z.Y, right, bottom-1
	case input.EdgeTop:
		b.X1, b.Y1, b.X2, b.Y2 = z.X, z.Y, right-1, z.Y
	case input.EdgeBottom:
		b.X1, b.Y1, b.X2, b.Y2 = z.X, bottom, right-1, bottom
	}
	return b, nil
}
