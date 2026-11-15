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
// Confirmed against a live PowerToys peer on 2026-08-27: with "Move mouse
// relatively" enabled, observed deltas ran from 0 to 23 pixels per packet,
// three orders of magnitude inside this bound.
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

// inRelativeBand reports whether v carries a relative delta.
//
// MWB brackets relative motion on both sides of zero, so there are two bands:
// one around +MoveMouseRelative and its mirror around -MoveMouseRelative.
func inRelativeBand(v int32) bool {
	d := relativeDelta1D(v)
	if d < 0 {
		d = -d
	}
	return d <= maxRelativeDelta
}

// relativeDelta1D removes the relative offset from one axis.
//
// The encoding is sign-magnitude, not a flat +100000 bias: PowerToys sends a
// non-negative delta d as +(100000+d) and a negative delta as -(100000+|d|).
// Subtracting the offset unconditionally turns dx=-23 (wire -100023) into
// -200023, so the sign of the wire value picks which way to correct.
func relativeDelta1D(v int32) int32 {
	if v < 0 {
		return v + protocol.MoveMouseRelative
	}
	return v - protocol.MoveMouseRelative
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
// A pair is relative when both axes sit in a band around the relative offset,
// or when either axis falls outside 0..absMax and so cannot be absolute.
func IsRelative(x, y int32) bool {
	if inRelativeBand(x) && inRelativeBand(y) {
		return true
	}
	return outsideAbsRange(x) || outsideAbsRange(y)
}

// outsideAbsRange reports whether v cannot be an absolute coordinate. MWB
// normalizes absolute positions to 0..absMax, so anything negative or above
// the ceiling is relative even if its delta is bigger than the band allows.
// Negative was previously not checked, which is what let -100023 reach
// MapAbsolute and clamp to 0.
func outsideAbsRange(v int32) bool {
	return v < 0 || v > absMax
}

// RelativeDelta extracts the signed delta from a relative coordinate pair.
func RelativeDelta(x, y int32) (int32, int32) {
	return relativeDelta1D(x), relativeDelta1D(y)
}

// ScaleDelta converts a pixel delta from the remote into ABS units.
//
// The result stays fractional. One pixel is 11.378 ABS units on a 5760-wide
// desktop, and rounding that to 11 per packet loses 3.3% of every movement in
// a single direction — a bias, not noise, so it accumulates over a slow drag.
// Cursor carries the fraction instead.
//
// The divisor is the desktop, not the target: the ABS range spans the whole
// desktop, so desktop is what converts pixels to ABS units. Scaling by the
// target would make one remote pixel cover more than one local pixel.
func (m Mapper) ScaleDelta(dx, dy int32) (float64, float64) {
	return m.ScaleDeltaF(float64(dx), float64(dy))
}

// ScaleDeltaF is ScaleDelta for deltas that are already fractional pixels.
//
// A local pointer reports accelerated motion such as 0.6 or 3.9 pixels per
// event. Truncating that to an int32 before scaling would throw away most of
// a slow movement, so the outbound path feeds the float straight through.
func (m Mapper) ScaleDeltaF(dx, dy float64) (float64, float64) {
	if m.desktop.W <= 0 || m.desktop.H <= 0 {
		return 0, 0
	}
	sx := dx / float64(m.desktop.W) * absMax
	sy := dy / float64(m.desktop.H) * absMax
	return sx, sy
}

// ScaleDeltaAspect is ScaleDeltaF for a peer screen whose shape differs from
// the desktop's. The ABS range always covers the peer's full width and full
// height, so scaling each axis by this desktop's own width and height moves
// the peer's pointer at different speeds per axis whenever the two screens'
// aspect ratios differ: from a 32:9 screen to a 16:9 one, horizontal motion
// runs at half the vertical speed.
//
// The vertical axis keeps ScaleDeltaF's scale. The horizontal axis is
// rescaled so one local pixel covers the same distance on the peer in both
// directions, given the peer's width/height ratio peerAspect. A non-positive
// peerAspect falls back to ScaleDeltaF.
func (m Mapper) ScaleDeltaAspect(dx, dy, peerAspect float64) (float64, float64) {
	sx, sy := m.ScaleDeltaF(dx, dy)
	if peerAspect <= 0 || m.desktop.H <= 0 {
		return sx, sy
	}
	localAspect := float64(m.desktop.W) / float64(m.desktop.H)
	return sx * localAspect / peerAspect, sy
}

// Cursor remembers the last absolute position written to the virtual mouse so
// relative motion can be replayed as absolute positioning. The uinput device
// stays ABS-only; libinput classifies a mixed ABS/REL pointer unpredictably.
type Cursor struct {
	x, y int32

	// remX and remY hold the sub-unit part of past motion. ABS coordinates are
	// integers but a pixel of remote movement is a fraction of one, so the
	// leftover is carried into the next packet rather than discarded.
	remX, remY float64
}

// Set records an absolute position, clamped to the ABS range. Any carried
// fraction is dropped: a jump is not a continuation of the motion before it.
func (c *Cursor) Set(x, y int32) {
	c.x = clamp(x, 0, absMax)
	c.y = clamp(y, 0, absMax)
	c.remX, c.remY = 0, 0
}

// Center places the cursor in the middle of the ABS range.
//
// The zero value sits at (0,0), which PinnedEdge reads as held against the left
// edge — so a daemon that had not yet received an absolute position would treat
// its first relative packet as a request to switch machines. Starting in the
// middle means the pointer has to actually travel to an edge to reach one.
func (c *Cursor) Center() { c.Set(absMax/2, absMax/2) }

// Position returns the last recorded position.
func (c *Cursor) Position() (int32, int32) { return c.x, c.y }

// ApplyDelta advances the cursor by a fractional ABS-unit delta and returns
// the integer position to write to the device.
func (c *Cursor) ApplyDelta(dx, dy float64) (int32, int32) {
	c.x, c.remX = advance(c.x, c.remX, dx)
	c.y, c.remY = advance(c.y, c.remY, dy)
	return c.x, c.y
}

// advance moves one axis, returning the new integer position and the fraction
// still owed. Position plus remainder is the exact location, so successive
// calls sum their deltas without loss and an out-and-back move returns to
// exactly where it started.
//
// An axis that hits an edge drops its remainder. Keeping it would let the
// fraction grow without bound while the cursor sat against the edge, and the
// first move back inward would go nowhere until that debt was paid off.
func advance(pos int32, rem, d float64) (int32, float64) {
	exact := float64(pos) + rem + d
	if exact <= 0 {
		return 0, 0
	}
	if exact >= absMax {
		return absMax, 0
	}
	whole := math.Trunc(exact)
	return int32(whole), exact - whole
}
