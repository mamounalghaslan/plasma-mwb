// Package display reports the logical geometry of the Plasma desktop.
package display

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"time"
)

// Rect is a logical-pixel rectangle on the virtual desktop.
type Rect struct {
	X, Y, W, H int
}

// Right returns the exclusive right edge.
func (r Rect) Right() int { return r.X + r.W }

// Bottom returns the exclusive bottom edge.
func (r Rect) Bottom() int { return r.Y + r.H }

// Output is a named, enabled display.
type Output struct {
	Name string
	Rect Rect
}

type kscreenOutput struct {
	Name    string  `json:"name"`
	Enabled bool    `json:"enabled"`
	Scale   float64 `json:"scale"`
	Pos     struct {
		X int `json:"x"`
		Y int `json:"y"`
	} `json:"pos"`
	Size struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"size"`
}

type kscreenReport struct {
	Outputs []kscreenOutput `json:"outputs"`
}

// ParseOutputs converts `kscreen-doctor -j` output into logical rectangles,
// skipping disabled outputs.
func ParseOutputs(jsonData []byte) ([]Output, error) {
	var report kscreenReport
	if err := json.Unmarshal(jsonData, &report); err != nil {
		return nil, fmt.Errorf("parse kscreen output: %w", err)
	}
	var outs []Output
	for _, o := range report.Outputs {
		if !o.Enabled {
			continue
		}
		scale := o.Scale
		if scale <= 0 {
			scale = 1
		}
		outs = append(outs, Output{
			Name: o.Name,
			Rect: Rect{
				X: o.Pos.X,
				Y: o.Pos.Y,
				// Round (not truncate) to handle fractional scaling correctly.
				// Truncation loses a pixel at the desktop edge under 125%, 150%, 175% scale.
				W: int(math.Round(float64(o.Size.Width) / scale)),
				H: int(math.Round(float64(o.Size.Height) / scale)),
			},
		})
	}
	return outs, nil
}

// Union returns the bounding box covering every output.
func Union(outs []Output) Rect {
	if len(outs) == 0 {
		return Rect{}
	}
	u := outs[0].Rect
	for _, o := range outs[1:] {
		r := o.Rect
		if r.X < u.X {
			u.W += u.X - r.X
			u.X = r.X
		}
		if r.Y < u.Y {
			u.H += u.Y - r.Y
			u.Y = r.Y
		}
		if r.Right() > u.Right() {
			u.W = r.Right() - u.X
		}
		if r.Bottom() > u.Bottom() {
			u.H = r.Bottom() - u.Y
		}
	}
	return u
}

// Find returns the rectangle of the named output.
func Find(outs []Output, name string) (Rect, bool) {
	for _, o := range outs {
		if o.Name == name {
			return o.Rect, true
		}
	}
	return Rect{}, false
}

// detectTimeout bounds the kscreen-doctor subprocess. It runs on every connect
// attempt, so a hung invocation would otherwise wedge the connect loop and
// make the daemon unkillable by SIGTERM.
const detectTimeout = 5 * time.Second

// DetectContext runs kscreen-doctor and parses the current outputs, aborting
// if ctx is cancelled.
func DetectContext(ctx context.Context) ([]Output, error) {
	out, err := exec.CommandContext(ctx, "kscreen-doctor", "-j").Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("run kscreen-doctor: %w: %s", ctx.Err(), err)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("run kscreen-doctor: %w: %s", err, bytes.TrimSpace(ee.Stderr))
		}
		return nil, fmt.Errorf("run kscreen-doctor: %w", err)
	}
	outs, err := ParseOutputs(out)
	if err != nil {
		return nil, err
	}
	if len(outs) == 0 {
		return nil, fmt.Errorf("no enabled outputs")
	}
	return outs, nil
}

// Detect runs DetectContext with a default timeout.
func Detect() ([]Output, error) {
	ctx, cancel := context.WithTimeout(context.Background(), detectTimeout)
	defer cancel()
	return DetectContext(ctx)
}
