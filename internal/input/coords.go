package input

import (
	"math"

	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

const absMax = 65535

// maxRelativeDelta bounds how far a single relative packet may move the
// cursor. It disambiguates the two encodings: absolute coordinates occupy
// 0..absMax, while relative ones cluster around protocol.MoveMouseRelative.
// 20000 leaves a 14465-unit gap above absMax, and no real single-packet
// mouse move approaches 20000 pixels.
//
// Provisional: the exact wire semantics are unconfirmed against a live
// PowerToys peer. Task 11 Step 3 verifies this against real traffic.
const maxRelativeDelta = 20000

// Mapper converts MWB's normalized coordinates into uinput ABS values.
//
// The uinput device's 0..absMax range spans the whole local virtual desktop,
// so landing the remote cursor inside a chosen target rectangle means
// rescaling into that sub-range.
type Mapper struct {
	desktop display.Rect
	target  display.Rect
}

// NewMapper returns a Mapper placing remote input inside target, which must
// lie within desktop. A zero target defaults to the whole desktop.
func NewMapper(desktop, target display.Rect) Mapper {
	if target.W <= 0 || target.H <= 0 {
		target = desktop
	}
	return Mapper{desktop: desktop, target: target}
}

func clamp(v, lo, hi int32) int32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func inRelativeBand(v int32) bool {
	d := v - protocol.MoveMouseRelative
	if d < 0 {
		d = -d
	}
	return d <= maxRelativeDelta
}

// MapAbsolute converts a normalized remote coordinate into a local ABS value.
func (m Mapper) MapAbsolute(x, y int32) (int32, int32) {
	x = clamp(x, 0, absMax)
	y = clamp(y, 0, absMax)

	if m.desktop.W <= 0 || m.desktop.H <= 0 {
		return x, y
	}

	// Fraction across the target, then position within the desktop.
	localX := float64(m.target.X-m.desktop.X) +
		(float64(x)/absMax)*float64(m.target.W)
	localY := float64(m.target.Y-m.desktop.Y) +
		(float64(y)/absMax)*float64(m.target.H)

	outX := int32(math.Round((localX / float64(m.desktop.W)) * absMax))
	outY := int32(math.Round((localY / float64(m.desktop.H)) * absMax))

	return clamp(outX, 0, absMax), clamp(outY, 0, absMax)
}

// IsRelative reports whether a coordinate pair encodes relative motion.
// A pair is relative when both axes sit in the band around the relative
// offset, or when either axis exceeds absMax and so cannot be absolute.
func IsRelative(x, y int32) bool {
	if inRelativeBand(x) && inRelativeBand(y) {
		return true
	}
	return x > absMax || y > absMax
}

// RelativeDelta extracts the signed delta from a relative coordinate pair.
func RelativeDelta(x, y int32) (int32, int32) {
	return x - protocol.MoveMouseRelative, y - protocol.MoveMouseRelative
}

// ScaleDelta converts a pixel delta from the remote into ABS units.
func (m Mapper) ScaleDelta(dx, dy int32) (int32, int32) {
	if m.desktop.W <= 0 || m.desktop.H <= 0 {
		return 0, 0
	}
	sx := int32(float64(dx) / float64(m.desktop.W) * absMax)
	sy := int32(float64(dy) / float64(m.desktop.H) * absMax)
	return sx, sy
}

// Cursor remembers the last absolute position written to the virtual mouse so
// relative motion can be replayed as absolute positioning. The uinput device
// stays ABS-only; libinput classifies a mixed ABS/REL pointer unpredictably.
type Cursor struct {
	x, y int32
}

// Set records an absolute position, clamped to the ABS range.
func (c *Cursor) Set(x, y int32) {
	c.x = clamp(x, 0, absMax)
	c.y = clamp(y, 0, absMax)
}

// Position returns the last recorded position.
func (c *Cursor) Position() (int32, int32) { return c.x, c.y }

// ApplyDelta advances the cursor by an ABS-unit delta and returns the result.
func (c *Cursor) ApplyDelta(dx, dy int32) (int32, int32) {
	c.Set(c.x+dx, c.y+dy)
	return c.x, c.y
}
