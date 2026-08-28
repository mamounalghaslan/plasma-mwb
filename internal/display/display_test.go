package display

import (
	"context"
	"testing"
	"time"
)

const twoOutputs = `{"outputs":[
 {"name":"eDP-1","enabled":true,"pos":{"x":0,"y":1440},
  "size":{"width":3840,"height":2400},"scale":2},
 {"name":"HDMI-A-1","enabled":true,"pos":{"x":0,"y":0},
  "size":{"width":5120,"height":1440},"scale":1},
 {"name":"DP-2","enabled":false,"pos":{"x":0,"y":0},
  "size":{"width":1920,"height":1080},"scale":1}]}`

func TestParseOutputsAppliesScaleAndSkipsDisabled(t *testing.T) {
	got, err := ParseOutputs([]byte(twoOutputs))
	if err != nil {
		t.Fatalf("ParseOutputs: %v", err)
	}
	want := []Output{
		{Name: "eDP-1", Rect: Rect{X: 0, Y: 1440, W: 1920, H: 1200}},
		{Name: "HDMI-A-1", Rect: Rect{X: 0, Y: 0, W: 5120, H: 1440}},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d outputs, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("output %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestUnionBoundingBox(t *testing.T) {
	got := Union([]Output{
		{Name: "eDP-1", Rect: Rect{X: 0, Y: 1440, W: 1920, H: 1200}},
		{Name: "HDMI-A-1", Rect: Rect{X: 0, Y: 0, W: 5120, H: 1440}},
	})
	want := Rect{X: 0, Y: 0, W: 5120, H: 2640}
	if got != want {
		t.Errorf("Union = %+v, want %+v", got, want)
	}
}

func TestUnionEmpty(t *testing.T) {
	if got := Union(nil); got != (Rect{}) {
		t.Errorf("Union(nil) = %+v, want zero Rect", got)
	}
}

func TestFindByName(t *testing.T) {
	outs, err := ParseOutputs([]byte(twoOutputs))
	if err != nil {
		t.Fatal(err)
	}
	r, ok := Find(outs, "HDMI-A-1")
	if !ok {
		t.Fatal("Find(HDMI-A-1) reported not found")
	}
	if want := (Rect{X: 0, Y: 0, W: 5120, H: 1440}); r != want {
		t.Errorf("Find = %+v, want %+v", r, want)
	}
	if _, ok := Find(outs, "DP-2"); ok {
		t.Error("disabled outputs must not be findable")
	}
}

func TestParseOutputsRoundsFractionalScale(t *testing.T) {
	// 2560/1.5 = 1706.67 -> 1707 rounded, 1706 truncated.
	const fractional = `{"outputs":[
	 {"name":"DP-1","enabled":true,"pos":{"x":0,"y":0},
	  "size":{"width":2560,"height":1440},"scale":1.5}]}`

	got, err := ParseOutputs([]byte(fractional))
	if err != nil {
		t.Fatal(err)
	}
	want := Output{Name: "DP-1", Rect: Rect{X: 0, Y: 0, W: 1707, H: 960}}
	if len(got) != 1 || got[0] != want {
		t.Errorf("ParseOutputs = %+v, want [%+v]", got, want)
	}
}

func TestDetectContextReturnsPromptlyWhenAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before the subprocess is ever started

	done := make(chan struct{})
	var err error
	go func() {
		_, err = DetectContext(ctx)
		close(done)
	}()

	select {
	case <-done:
		if err == nil {
			t.Fatal("DetectContext with an already-cancelled context returned no error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DetectContext did not return promptly for an already-cancelled context")
	}
}
