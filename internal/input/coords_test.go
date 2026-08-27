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
}
