package input

import (
	"math"
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/display"
)

func TestMapAbsoluteIdentityWhenTargetIsWholeDesktop(t *testing.T) {
	d := display.Rect{X: 0, Y: 0, W: 5120, H: 2640}
	m := NewMapper(d, d)
	cases := []struct{ x, y, wantX, wantY int32 }{
		{0, 0, 0, 0},
		{65535, 65535, 65535, 65535},
		{32768, 32768, 32768, 32768},
	}
	for _, c := range cases {
		gx, gy := m.MapAbsolute(c.x, c.y)
		if gx != c.wantX || gy != c.wantY {
			t.Errorf("MapAbsolute(%d,%d) = (%d,%d), want (%d,%d)",
				c.x, c.y, gx, gy, c.wantX, c.wantY)
		}
	}
}

func TestMapAbsoluteIntoTargetSubRect(t *testing.T) {
	// Desktop: G9 on top, internal panel below it.
	desktop := display.Rect{X: 0, Y: 0, W: 5120, H: 2640}
	// Target only the G9: full width, top 1440 rows.
	target := display.Rect{X: 0, Y: 0, W: 5120, H: 1440}
	m := NewMapper(desktop, target)

	// Remote top-left maps to the target's top-left, which is the desktop's.
	if gx, gy := m.MapAbsolute(0, 0); gx != 0 || gy != 0 {
		t.Errorf("top-left = (%d,%d), want (0,0)", gx, gy)
	}
	// Remote bottom-right maps to the target's bottom edge (1440/2640).
	gx, gy := m.MapAbsolute(65535, 65535)
	if gx != 65535 {
		t.Errorf("bottom-right x = %d, want 65535", gx)
	}
	if want := int32(35746); gy != want {
		t.Errorf("bottom-right y = %d, want %d", gy, want)
	}
}

func TestMapAbsoluteClampsOutOfRange(t *testing.T) {
	d := display.Rect{X: 0, Y: 0, W: 1920, H: 1200}
	m := NewMapper(d, d)
	if gx, _ := m.MapAbsolute(-500, 0); gx != 0 {
		t.Errorf("negative x = %d, want clamp to 0", gx)
	}
	if gx, _ := m.MapAbsolute(99999, 0); gx != 65535 {
		t.Errorf("oversized x = %d, want clamp to 65535", gx)
	}
}

func TestRelativeDetectionAndDelta(t *testing.T) {
	if IsRelative(500, 500) {
		t.Error("small values must not be treated as relative")
	}
	if !IsRelative(100005, 99990) {
		t.Error("values at or above the relative offset must be relative")
	}
	dx, dy := RelativeDelta(100005, 99990)
	if dx != 5 || dy != -10 {
		t.Errorf("RelativeDelta = (%d,%d), want (5,-10)", dx, dy)
	}

	// Both deltas negative: an ordinary up-left diagonal move.
	if !IsRelative(99995, 99990) {
		t.Error("a pair with both deltas negative must be relative")
	}
	if dx, dy := RelativeDelta(99995, 99990); dx != -5 || dy != -10 {
		t.Errorf("RelativeDelta(99995,99990) = (%d,%d), want (-5,-10)", dx, dy)
	}
	// A large single-axis delta still exceeds absMax and must be relative.
	if !IsRelative(125000, 100000) {
		t.Error("a value above absMax cannot be absolute")
	}
	// Absolute extremes must never be read as relative.
	if IsRelative(65535, 65535) {
		t.Error("the maximum absolute coordinate must not be relative")
	}
	if IsRelative(0, 0) {
		t.Error("the origin must not be relative")
	}
}

func TestMapAbsoluteIntoOffsetTarget(t *testing.T) {
	// Ultrawide on top, internal panel below it.
	desktop := display.Rect{X: 0, Y: 0, W: 5120, H: 2640}
	target := display.Rect{X: 0, Y: 1440, W: 1920, H: 1200}
	m := NewMapper(desktop, target)

	// The remote's top-left must land at the target's top-left, which is
	// 1440/2640 of the way down the desktop.
	gx, gy := m.MapAbsolute(0, 0)
	if gx != 0 {
		t.Errorf("top-left x = %d, want 0", gx)
	}
	if gy != 35746 {
		t.Errorf("top-left y = %d, want 35746", gy)
	}

	// The remote's bottom-right must land at the target's bottom-right.
	gx, gy = m.MapAbsolute(65535, 65535)
	if gy != 65535 {
		t.Errorf("bottom-right y = %d, want 65535", gy)
	}
	// Expected gx: target is 1920 pixels wide in a 5120-pixel desktop,
	// so max maps to (1920/5120)*65535 = 24576.3... ≈ 24576.
	if want := int32(24576); gx != want {
		t.Errorf("bottom-right x = %d, want %d; a 1920-wide target inside a 5120-wide desktop must not reach the desktop edge", gx, want)
	}
}

func TestNewMapperSubstitutesDesktopForEmptyTarget(t *testing.T) {
	d := display.Rect{X: 0, Y: 0, W: 1920, H: 1200}
	for name, target := range map[string]display.Rect{
		"zero":     {},
		"negative": {X: 0, Y: 0, W: -100, H: -100},
	} {
		m := NewMapper(d, target)
		if gx, gy := m.MapAbsolute(65535, 65535); gx != 65535 || gy != 65535 {
			t.Errorf("%s target: MapAbsolute(max) = (%d,%d), want (65535,65535)", name, gx, gy)
		}
	}
}

func TestScaleDeltaConvertsPixelsToAbsUnits(t *testing.T) {
	d := display.Rect{X: 0, Y: 0, W: 1920, H: 1200}
	m := NewMapper(d, d)
	dx, dy := m.ScaleDelta(7, -3)
	// 7/1920*65535 = 238.93;  -3/1200*65535 = -163.84. The fraction is kept:
	// rounding here is what used to bias every slow movement.
	if math.Abs(dx-238.93) > 0.01 || math.Abs(dy-(-163.84)) > 0.01 {
		t.Errorf("ScaleDelta(7,-3) = (%.2f,%.2f), want (238.93,-163.84)", dx, dy)
	}
}

func TestScaleDeltaOnZeroDesktopIsSafe(t *testing.T) {
	m := NewMapper(display.Rect{}, display.Rect{})
	if dx, dy := m.ScaleDelta(5, 5); dx != 0 || dy != 0 {
		t.Errorf("ScaleDelta on a zero desktop = (%.2f,%.2f), want (0,0)", dx, dy)
	}
}

func TestCursorApplyDeltaAccumulates(t *testing.T) {
	var c Cursor
	c.Set(1000, 2000)
	if x, y := c.ApplyDelta(50, -100); x != 1050 || y != 1900 {
		t.Errorf("ApplyDelta = (%d,%d), want (1050,1900)", x, y)
	}
	if x, y := c.Position(); x != 1050 || y != 1900 {
		t.Errorf("Position = (%d,%d), want (1050,1900)", x, y)
	}
}

func TestCursorClampsToAbsRange(t *testing.T) {
	var c Cursor
	c.Set(65500, 20)
	if x, y := c.ApplyDelta(100, -100); x != 65535 || y != 0 {
		t.Errorf("ApplyDelta = (%d,%d), want (65535,0)", x, y)
	}
}

// TestNegativeRelativeEncoding is the live-traffic finding from 2026-08-27.
//
// With "Move mouse relatively" enabled in PowerToys, the peer does not offset
// every delta by +100000. It sends sign-magnitude around the offset: a
// non-negative delta d goes out as +(100000+d), a negative one as -(100000+|d|).
// These are verbatim samples from the daemon's debug log; before the fix the
// negative ones were misread as absolute coordinates and clamped to 0, which
// slammed the pointer into the top-left corner on every leftward move.
func TestNegativeRelativeEncoding(t *testing.T) {
	cases := []struct {
		x, y           int32
		wantDx, wantDy int32
	}{
		{-100023, -100004, -23, -4}, // observed
		{-100010, -100002, -10, -2}, // observed
		{-100004, 100000, -4, 0},    // observed: +100000 is dy == 0
		{-100016, -100003, -16, -3}, // observed
		{100005, 99990, 5, -10},     // the positive band still decodes
	}
	for _, c := range cases {
		if !IsRelative(c.x, c.y) {
			t.Errorf("IsRelative(%d,%d) = false, want true", c.x, c.y)
			continue
		}
		if dx, dy := RelativeDelta(c.x, c.y); dx != c.wantDx || dy != c.wantDy {
			t.Errorf("RelativeDelta(%d,%d) = (%d,%d), want (%d,%d)",
				c.x, c.y, dx, dy, c.wantDx, c.wantDy)
		}
	}
}

// TestNegativeRelativeIsNotMistakenForAbsolute pins the specific failure the
// user hit: a negative relative packet reaching MapAbsolute clamps to (0,0).
func TestNegativeRelativeIsNotMistakenForAbsolute(t *testing.T) {
	if IsRelative(-100023, -100004) == false {
		t.Fatal("negative relative packet classified as absolute — this is the top-left-corner jump")
	}
}

// TestSlowMotionDoesNotFallShort covers the precision half of "seamless".
//
// With the G9 attached the desktop is 5760px wide, so one remote pixel is
// 65535/5760 = 11.378 ABS units. Truncating each packet to 11 loses 3.3% of
// every movement, always in the same direction, so a slow drag lands short of
// where the hand actually went. Relative mode makes this the only code path
// pointer motion takes, so the error is no longer hypothetical.
func TestSlowMotionDoesNotFallShort(t *testing.T) {
	d := display.Rect{X: 0, Y: 0, W: 5760, H: 1200}
	m := NewMapper(d, d)

	var c Cursor
	c.Set(0, 0)
	const steps = 600
	for i := 0; i < steps; i++ {
		c.ApplyDelta(m.ScaleDelta(1, 0))
	}

	x, _ := c.Position()
	gotPx := float64(x) / absMax * float64(d.W)
	if math.Abs(gotPx-steps) > 1 {
		t.Errorf("%d one-pixel moves landed %.1fpx from the origin, want %d±1", steps, gotPx, steps)
	}
}

// TestSlowMotionRoundTripsToTheOrigin asserts the carry is symmetric: moving
// out and back the same number of pixels must return to the exact start, or
// the pointer creeps a little further every time the hand wiggles.
func TestSlowMotionRoundTripsToTheOrigin(t *testing.T) {
	d := display.Rect{X: 0, Y: 0, W: 5760, H: 1200}
	m := NewMapper(d, d)

	var c Cursor
	c.Set(30000, 600)
	for i := 0; i < 600; i++ {
		c.ApplyDelta(m.ScaleDelta(1, 1))
	}
	for i := 0; i < 600; i++ {
		c.ApplyDelta(m.ScaleDelta(-1, -1))
	}
	if x, y := c.Position(); x != 30000 || y != 600 {
		t.Errorf("round trip ended at (%d,%d), want (30000,600)", x, y)
	}
}

// TestCursorDropsCarryAtTheEdge: a cursor parked against an edge must move the
// instant it is pushed back inward. If the clamped remainder kept accumulating,
// coming off the edge would stall until the parked fraction was paid off.
func TestCursorDropsCarryAtTheEdge(t *testing.T) {
	var c Cursor
	c.Set(65530, 0)
	for i := 0; i < 100; i++ {
		c.ApplyDelta(1.5, -1.5)
	}
	if x, y := c.Position(); x != absMax || y != 0 {
		t.Fatalf("cursor did not pin to the corner: (%d,%d)", x, y)
	}
	if x, y := c.ApplyDelta(-2, 2); x != 65533 || y != 2 {
		t.Errorf("first move off the edge = (%d,%d), want (65533,2)", x, y)
	}
}

// TestCursorSetDropsCarry: an absolute reposition is a jump, not a continuation,
// so any fraction carried from earlier relative motion must not leak into it.
func TestCursorSetDropsCarry(t *testing.T) {
	var c Cursor
	c.ApplyDelta(0.9, 0.9)
	c.Set(1000, 2000)
	if x, y := c.ApplyDelta(0.2, 0.2); x != 1000 || y != 2000 {
		t.Errorf("ApplyDelta after Set = (%d,%d), want (1000,2000) — Set must drop the carry", x, y)
	}
}

// TestCursorStartsAwayFromEveryEdge: the zero value is (0,0), which reads as
// held against the left edge. A daemon that starts there would treat its first
// relative packet as a request to hand control to another machine.
func TestCursorStartsAwayFromEveryEdge(t *testing.T) {
	var c Cursor
	if got := c.PinnedEdge(); got != EdgeLeft {
		t.Fatalf("zero-value cursor is %v; this test is guarding the wrong thing", got)
	}
	c.Center()
	if got := c.PinnedEdge(); got != EdgeNone {
		t.Errorf("centred cursor is pinned to %v, want no edge", got)
	}
}

func TestScaleDeltaFKeepsFractionalPixels(t *testing.T) {
	m := NewMapper(display.Rect{W: 1920, H: 1080}, display.Rect{})
	sx, sy := m.ScaleDeltaF(0.5, -0.25)
	if want := 0.5 / 1920 * absMax; math.Abs(sx-want) > 1e-9 {
		t.Errorf("sx = %v, want %v", sx, want)
	}
	if want := -0.25 / 1080 * absMax; math.Abs(sy-want) > 1e-9 {
		t.Errorf("sy = %v, want %v", sy, want)
	}
	if x, y := (Mapper{}).ScaleDeltaF(3, 4); x != 0 || y != 0 {
		t.Errorf("zero desktop: got (%v, %v), want (0, 0)", x, y)
	}
}

// A 32:9 desktop driving a 16:9 peer: the same pixel distance must cover the
// same fraction of the peer's height and of the peer's width scaled by its
// aspect, i.e. equal on-screen distance in both axes.
func TestScaleDeltaAspectEvensOutAxesForAWideDesktop(t *testing.T) {
	m := NewMapper(display.Rect{W: 5120, H: 1440}, display.Rect{})
	const peerAspect = 16.0 / 9
	sx, sy := m.ScaleDeltaAspect(100, 100, peerAspect)
	// On the peer, x travels sx/absMax of its width and y sy/absMax of its
	// height; width = aspect * height, so the distances match when
	// sx*aspect == sy.
	if got, want := sx*peerAspect, sy; math.Abs(got-want) > 1e-6 {
		t.Errorf("peer distance x = %v heights, y = %v heights; want equal", got/absMax, want/absMax)
	}
	if want := 100.0 / 1440 * absMax; math.Abs(sy-want) > 1e-9 {
		t.Errorf("sy = %v, want the unchanged vertical scale %v", sy, want)
	}
}

func TestScaleDeltaAspectIsANoOpForAMatchingShape(t *testing.T) {
	m := NewMapper(display.Rect{W: 1920, H: 1080}, display.Rect{})
	ax, ay := m.ScaleDeltaAspect(7, -3, 16.0/9)
	fx, fy := m.ScaleDeltaF(7, -3)
	if math.Abs(ax-fx) > 1e-9 || math.Abs(ay-fy) > 1e-9 {
		t.Errorf("16:9 desktop: got (%v, %v), want ScaleDeltaF's (%v, %v)", ax, ay, fx, fy)
	}
	if x, y := m.ScaleDeltaAspect(7, -3, 0); math.Abs(x-fx) > 1e-9 || math.Abs(y-fy) > 1e-9 {
		t.Errorf("zero aspect: got (%v, %v), want ScaleDeltaF's", x, y)
	}
}
