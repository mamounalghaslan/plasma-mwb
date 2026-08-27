package input

import (
	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

const absMax = 65535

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

	outX := int32((localX / float64(m.desktop.W)) * absMax)
	outY := int32((localY / float64(m.desktop.H)) * absMax)

	return clamp(outX, 0, absMax), clamp(outY, 0, absMax)
}

// IsRelative reports whether a coordinate pair encodes relative motion.
func IsRelative(x, y int32) bool {
	return x >= protocol.MoveMouseRelative || y >= protocol.MoveMouseRelative
}

// RelativeDelta extracts the signed delta from a relative coordinate pair.
func RelativeDelta(x, y int32) (int32, int32) {
	return x - protocol.MoveMouseRelative, y - protocol.MoveMouseRelative
}
