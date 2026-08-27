package dbus

import (
	"testing"

	godbus "github.com/godbus/dbus/v5"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

func TestPropsFromSnapshot(t *testing.T) {
	snap := state.Snapshot{
		Phase:          state.Connected,
		Host:           "192.168.1.100",
		MachineName:    "linux",
		RemoteName:     "DESKTOP-WIN",
		HasFocus:       true,
		ConnectedSince: 1756300000,
		Configured:     true,
	}
	props := PropsFromSnapshot(snap)

	want := map[string]any{
		"State":          "connected",
		"Host":           "192.168.1.100",
		"MachineName":    "linux",
		"RemoteName":     "DESKTOP-WIN",
		"HasFocus":       true,
		"ConnectedSince": int64(1756300000),
		"LastError":      "",
		"Configured":     true,
	}
	if len(props) != len(want) {
		t.Fatalf("got %d properties, want %d", len(props), len(want))
	}
	for k, w := range want {
		v, ok := props[k]
		if !ok {
			t.Errorf("missing property %q", k)
			continue
		}
		if v.Value() != w {
			t.Errorf("%s = %v (%T), want %v (%T)", k, v.Value(), v.Value(), w, w)
		}
	}
}

func TestPropsUseVariantTypes(t *testing.T) {
	props := PropsFromSnapshot(state.Snapshot{Phase: state.Disconnected})
	if _, ok := props["State"].Value().(string); !ok {
		t.Error("State must marshal as a string")
	}
	if _, ok := props["ConnectedSince"].Value().(int64); !ok {
		t.Error("ConnectedSince must marshal as int64 (D-Bus 'x')")
	}
	var _ godbus.Variant = props["State"]
}
