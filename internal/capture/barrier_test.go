package capture

import (
	"errors"
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"
)

var (
	zoneA = Zone{W: 1920, H: 1080, X: 0, Y: 0}
	zoneB = Zone{W: 2560, H: 1440, X: 1920, Y: 0}
)

func TestBarrierForRightEdge(t *testing.T) {
	got, err := BarrierFor([]Zone{zoneA}, input.EdgeRight, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := Barrier{ID: 1, X1: 1920, Y1: 0, X2: 1920, Y2: 1079}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestBarrierForLeftTopBottom(t *testing.T) {
	z := Zone{W: 1920, H: 1080, X: 100, Y: 50}
	tests := []struct {
		edge input.Edge
		want Barrier
	}{
		{input.EdgeLeft, Barrier{ID: 7, X1: 100, Y1: 50, X2: 100, Y2: 1129}},
		{input.EdgeTop, Barrier{ID: 7, X1: 100, Y1: 50, X2: 2019, Y2: 50}},
		{input.EdgeBottom, Barrier{ID: 7, X1: 100, Y1: 1130, X2: 2019, Y2: 1130}},
		{input.EdgeRight, Barrier{ID: 7, X1: 2020, Y1: 50, X2: 2020, Y2: 1129}},
	}
	for _, tt := range tests {
		t.Run(tt.edge.String(), func(t *testing.T) {
			got, err := BarrierFor([]Zone{z}, tt.edge, 7)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestBarrierForPicksExtremeZone(t *testing.T) {
	zones := []Zone{zoneA, zoneB}

	right, err := BarrierFor(zones, input.EdgeRight, 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Barrier{ID: 1, X1: 4480, Y1: 0, X2: 4480, Y2: 1439}); right != want {
		t.Errorf("right: got %+v, want %+v", right, want)
	}

	left, err := BarrierFor(zones, input.EdgeLeft, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Barrier{ID: 2, X1: 0, Y1: 0, X2: 0, Y2: 1079}); left != want {
		t.Errorf("left: got %+v, want %+v", left, want)
	}

	// The order the portal lists zones in must not matter.
	swapped, err := BarrierFor([]Zone{zoneB, zoneA}, input.EdgeRight, 1)
	if err != nil || swapped != right {
		t.Errorf("swapped order: got %+v, %v; want %+v", swapped, err, right)
	}
}

func TestBarrierForRejectsSharedEdge(t *testing.T) {
	tests := []struct {
		name  string
		zones []Zone
		edge  input.Edge
	}{
		{
			// Side by side, so both zones reach the top: there is no single
			// zone that owns the top edge.
			name:  "top of side-by-side outputs",
			zones: []Zone{zoneA, zoneB},
			edge:  input.EdgeTop,
		},
		{
			// Stacked, so both zones end at x=1920.
			name:  "right of stacked outputs",
			zones: []Zone{zoneA, {W: 1920, H: 1080, X: 0, Y: 1080}},
			edge:  input.EdgeRight,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := BarrierFor(tt.zones, tt.edge, 1)
			if !errors.Is(err, ErrNoOuterEdge) {
				t.Fatalf("err = %v, want ErrNoOuterEdge", err)
			}
		})
	}
}

func TestBarrierIDMustBeNonZero(t *testing.T) {
	if _, err := BarrierFor([]Zone{zoneA}, input.EdgeRight, 0); err == nil {
		t.Fatal("id 0 accepted; the portal reserves it for 'unknown barrier'")
	}
}

func TestBarrierForRejectsUnusableInput(t *testing.T) {
	tests := []struct {
		name  string
		zones []Zone
		edge  input.Edge
	}{
		{"no zones", nil, input.EdgeRight},
		{"no edge", []Zone{zoneA}, input.EdgeNone},
		{"empty zone", []Zone{{W: 0, H: 1080}}, input.EdgeRight},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := BarrierFor(tt.zones, tt.edge, 1); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}
