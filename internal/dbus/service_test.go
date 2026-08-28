package dbus

import (
	"errors"
	"strings"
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

// fakeActions records what the service asks the app to do.
type fakeActions struct {
	connectCalls    int
	disconnectCalls int
	host, name      string

	setKey        string
	setKeyCalls   int
	setKeyErr     error
	clearKeyCalls int
	clearKeyErr   error
}

func (f *fakeActions) Connect() error    { f.connectCalls++; return nil }
func (f *fakeActions) Disconnect() error { f.disconnectCalls++; return nil }

func (f *fakeActions) SetConfig(host, name string) error {
	f.host, f.name = host, name
	return nil
}

func (f *fakeActions) SetSecurityKey(key string) error {
	f.setKeyCalls++
	f.setKey = key
	return f.setKeyErr
}

func (f *fakeActions) ClearSecurityKey() error {
	f.clearKeyCalls++
	return f.clearKeyErr
}

// TestSetSecurityKeyReachesTheActions asserts the method is wired at all: the
// applet's only way to set a key is this call, and a silently missing method
// looks to the user like the key did not save.
func TestSetSecurityKeyReachesTheActions(t *testing.T) {
	a := &fakeActions{}
	s := New(state.NewStore(), a)

	if err := s.SetSecurityKey("hunter2"); err != nil {
		t.Fatalf("SetSecurityKey: %v", err)
	}
	if a.setKey != "hunter2" {
		t.Errorf("actions received key %q, want %q", a.setKey, "hunter2")
	}
}

// TestSetSecurityKeyRejectsAnEmptyKey: clearing is ClearSecurityKey's job.
// Writing an empty string would store a key that can never authenticate.
func TestSetSecurityKeyRejectsAnEmptyKey(t *testing.T) {
	a := &fakeActions{}
	s := New(state.NewStore(), a)

	if err := s.SetSecurityKey(""); err == nil {
		t.Error("SetSecurityKey accepted an empty key")
	}
	if a.setKeyCalls != 0 {
		t.Error("an empty key was passed through to the wallet")
	}
}

func TestClearSecurityKeyReachesTheActions(t *testing.T) {
	a := &fakeActions{}
	s := New(state.NewStore(), a)

	if err := s.ClearSecurityKey(); err != nil {
		t.Fatalf("ClearSecurityKey: %v", err)
	}
	if a.clearKeyCalls != 1 {
		t.Errorf("ClearSecurityKey called the actions %d times, want 1", a.clearKeyCalls)
	}
}

// TestSetSecurityKeyReportsWalletFailures: a locked wallet must surface to the
// applet as a D-Bus error, not a silent success.
func TestSetSecurityKeyReportsWalletFailures(t *testing.T) {
	a := &fakeActions{setKeyErr: errors.New("wallet is locked")}
	s := New(state.NewStore(), a)

	if err := s.SetSecurityKey("hunter2"); err == nil {
		t.Error("SetSecurityKey reported success when the wallet failed")
	}
}

// TestNoPropertyExposesTheKey guards the write-only rule. PropsFromSnapshot is
// the single source of the exported property set, so checking it here catches
// any future snapshot field that would leak the secret onto the bus.
func TestNoPropertyExposesTheKey(t *testing.T) {
	props := PropsFromSnapshot(state.Snapshot{})
	for name := range props {
		lower := strings.ToLower(name)
		if strings.Contains(lower, "key") || strings.Contains(lower, "secret") {
			t.Errorf("property %q would expose the security key over D-Bus", name)
		}
	}
}
