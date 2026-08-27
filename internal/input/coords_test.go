package input

import (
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
	// 7/1920*65535 = 238.9 -> 238;  -3/1200*65535 = -163.8 -> -163
	if dx != 238 || dy != -163 {
		t.Errorf("ScaleDelta(7,-3) = (%d,%d), want (238,-163)", dx, dy)
	}
}

func TestScaleDeltaOnZeroDesktopIsSafe(t *testing.T) {
	m := NewMapper(display.Rect{}, display.Rect{})
	if dx, dy := m.ScaleDelta(5, 5); dx != 0 || dy != 0 {
		t.Errorf("ScaleDelta on a zero desktop = (%d,%d), want (0,0)", dx, dy)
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
