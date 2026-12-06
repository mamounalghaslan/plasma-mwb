package dbus

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	godbus "github.com/godbus/dbus/v5"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

func TestPropsFromSnapshot(t *testing.T) {
	snap := state.Snapshot{
		Phase:          state.Connected,
		Host:           "192.168.1.100",
		MachineName:    "linux",
		RemoteName:     "DESKTOP-WIN",
		Direction:      state.DirectionRemoteHere,
		ConnectedSince: 1756300000,
		Configured:     true,
		ControlWindows: true,
		WindowsScreen:  "4480x1440",

		KeepAwake:          true,
		KeepAwakeMatchLock: true,
		KeepAwakeMinutes:   5,
		LocalLockMinutes:   10,
		KeepingAwake:       true,
		KeepAwakeError:     "no activity",
	}
	props := PropsFromSnapshot(snap)

	want := map[string]any{
		"State":          "connected",
		"Host":           "192.168.1.100",
		"MachineName":    "linux",
		"RemoteName":     "DESKTOP-WIN",
		"Direction":      "remote-here",
		"HasFocus":       true,
		"ControlWindows": true,
		"WindowsScreen":  "4480x1440",
		"ConnectedSince": int64(1756300000),
		"LastError":      "",
		"Configured":     true,

		"KeepAwake":          true,
		"KeepAwakeMatchLock": true,
		"KeepAwakeMinutes":   uint32(5),
		"LocalLockMinutes":   uint32(10),
		"KeepingAwake":       true,
		"KeepAwakeError":     "no activity",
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
	for _, name := range []string{"KeepAwakeMinutes", "LocalLockMinutes"} {
		if got := props[name].Signature().String(); got != "u" {
			t.Errorf("%s signature = %q, want u", name, got)
		}
	}
	if got := props["KeepingAwake"].Signature().String(); got != "b" {
		t.Errorf("KeepingAwake signature = %q, want b", got)
	}
	if got := props["KeepAwakeError"].Signature().String(); got != "s" {
		t.Errorf("KeepAwakeError signature = %q, want s", got)
	}
}

// fakeActions records what the service asks the app to do.
type fakeActions struct {
	connectCalls    int
	disconnectCalls int
	host, name      string

	// mu guards the control fields: the bus test reads them from the test
	// goroutine while the method runs on the service's.
	mu           sync.Mutex
	controlCalls []bool
	controlErr   error
	screenCalls  []string
	screenErr    error
	awakeCalls   []awakeCall
	awakeErr     error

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

func (f *fakeActions) SetControlWindows(on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.controlCalls = append(f.controlCalls, on)
	return f.controlErr
}

func (f *fakeActions) calls() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.controlCalls...)
}

func (f *fakeActions) failWith(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.controlErr = err
}

func (f *fakeActions) SetWindowsScreen(size string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.screenCalls = append(f.screenCalls, size)
	return f.screenErr
}

type awakeCall struct {
	enabled, matchLock bool
	minutes            uint32
}

func (f *fakeActions) SetKeepAwake(enabled, matchLock bool, minutes uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.awakeCalls = append(f.awakeCalls, awakeCall{enabled, matchLock, minutes})
	return f.awakeErr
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

// HasFocus is deprecated but kept for one release: an applet built before
// Direction existed reads only it, and it must keep meaning "the peer is
// driving this machine".
func TestPropsIncludeDirectionAndDerivedHasFocus(t *testing.T) {
	for _, tc := range []struct {
		direction string
		hasFocus  bool
	}{
		{state.DirectionRemoteHere, true},
		{state.DirectionHereRemote, false},
		{state.DirectionLocal, false},
	} {
		props := PropsFromSnapshot(state.Snapshot{Direction: tc.direction})
		if got := props["Direction"].Value(); got != tc.direction {
			t.Errorf("Direction for %q = %v", tc.direction, got)
		}
		if got := props["HasFocus"].Value(); got != tc.hasFocus {
			t.Errorf("HasFocus for Direction %q = %v, want %v", tc.direction, got, tc.hasFocus)
		}
	}
}

// A zero Snapshot has no Direction; the bus must still publish a valid one.
func TestPropsDirectionDefaultsToLocal(t *testing.T) {
	props := PropsFromSnapshot(state.Snapshot{})
	if got := props["Direction"].Value(); got != "local" {
		t.Errorf("Direction of a zero snapshot = %v, want local", got)
	}
}

func TestPropsIncludeControlWindows(t *testing.T) {
	for _, on := range []bool{true, false} {
		props := PropsFromSnapshot(state.Snapshot{ControlWindows: on})
		if got := props["ControlWindows"].Value(); got != on {
			t.Errorf("ControlWindows = %v, want %v", got, on)
		}
	}
}

func TestSetControlWindowsCallsAction(t *testing.T) {
	a := &fakeActions{}
	s := New(state.NewStore(), a)

	if err := s.SetControlWindows(true); err != nil {
		t.Fatalf("SetControlWindows(true): %v", err)
	}
	if err := s.SetControlWindows(false); err != nil {
		t.Fatalf("SetControlWindows(false): %v", err)
	}
	if got := a.calls(); len(got) != 2 || !got[0] || got[1] {
		t.Errorf("actions received %v, want [true false]", got)
	}
}

// An action error must reach the caller as a D-Bus error, the same kind the
// other methods return, so the applet can show why the toggle did not take.
func TestSetControlWindowsReportsActionErrors(t *testing.T) {
	a := &fakeActions{}
	a.failWith(errors.New("not configured"))
	s := New(state.NewStore(), a)

	err := s.SetControlWindows(true)
	if err == nil {
		t.Fatal("SetControlWindows reported success when the action failed")
	}
	want := godbus.MakeFailedError(errors.New("x")).Name
	if err.Name != want {
		t.Errorf("error name = %q, want %q (as the other methods)", err.Name, want)
	}
	if !strings.Contains(err.Error(), "not configured") {
		t.Errorf("error %q lost the action's message", err)
	}
}

// busConfig is the whole configuration of the private test bus. It has no
// service directories on purpose: a stock session config would let a call to
// a well-known name auto-launch the user's real desktop services. See
// internal/capture/fakeportal_test.go.
const busConfig = `<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>session</type>
  <listen>unix:dir=%s</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
    <allow user="*"/>
  </policy>
</busconfig>
`

// startBus runs a private dbus-daemon with busConfig and returns its address.
// The environment is scrubbed so nothing it starts can reach the desktop.
func startBus(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed")
	}
	dir := t.TempDir()
	conf := filepath.Join(dir, "bus.conf")
	if err := os.WriteFile(conf, []byte(fmt.Sprintf(busConfig, dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "--config-file="+conf, "--nofork", "--print-address")
	var env []string
	for _, kv := range os.Environ() {
		switch name, _, _ := strings.Cut(kv, "="); name {
		case "WAYLAND_DISPLAY", "DISPLAY", "DBUS_SESSION_BUS_ADDRESS", "XDG_CURRENT_DESKTOP":
		default:
			env = append(env, kv)
		}
	}
	cmd.Env = env
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dbus-daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || len(addr) < 2 {
		t.Fatalf("read dbus-daemon address: %q, %v", addr, err)
	}
	return addr[:len(addr)-1]
}

// exported starts a private bus, exports a Service on it and returns a client
// connection to the same bus.
func exported(t *testing.T, store *state.Store, a Actions) *godbus.Conn {
	t.Helper()
	addr := startBus(t)
	srv, err := godbus.Connect(addr)
	if err != nil {
		t.Fatalf("connect to private bus: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	if err := New(store, a).Export(srv); err != nil {
		t.Fatalf("Export: %v", err)
	}
	cli, err := godbus.Connect(addr)
	if err != nil {
		t.Fatalf("connect to private bus: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func TestIntrospectionListsNewMembers(t *testing.T) {
	cli := exported(t, state.NewStore(), &fakeActions{})

	var xml string
	err := cli.Object(ServiceName, ObjectPath).
		Call("org.freedesktop.DBus.Introspectable.Introspect", 0).Store(&xml)
	if err != nil {
		t.Fatalf("Introspect: %v", err)
	}
	for _, member := range []string{
		`name="Direction"`, `name="ControlWindows"`, `name="SetControlWindows"`, `name="HasFocus"`,
		`name="WindowsScreen"`, `name="SetWindowsScreen"`,
		`name="SetKeepAwake"`, `name="KeepAwakeMinutes"`, `name="KeepingAwake"`,
	} {
		if !strings.Contains(xml, member) {
			t.Errorf("introspection lacks %s:\n%s", member, xml)
		}
	}
}

// End to end over a private bus: the property carries the store's Direction,
// the method reaches the action, and a failing action comes back as an error.
func TestDirectionAndControlWindowsOverTheBus(t *testing.T) {
	store := state.NewStore()
	a := &fakeActions{}
	cli := exported(t, store, a)
	obj := cli.Object(ServiceName, ObjectPath)

	get := func(name string) any {
		t.Helper()
		v, err := obj.GetProperty(Interface + "." + name)
		if err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		return v.Value()
	}
	if got := get("Direction"); got != "local" {
		t.Errorf("initial Direction = %v, want local", got)
	}

	store.Update(func(s *state.Snapshot) { s.Direction = state.DirectionHereRemote })
	deadline := time.Now().Add(2 * time.Second)
	for get("Direction") != "here-remote" {
		if time.Now().After(deadline) {
			t.Fatalf("Direction never became here-remote (is %v)", get("Direction"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if get("HasFocus") != false {
		t.Error("HasFocus true while this machine drives the peer")
	}

	if err := obj.Call(Interface+".SetControlWindows", 0, true).Err; err != nil {
		t.Fatalf("SetControlWindows over the bus: %v", err)
	}
	if got := a.calls(); len(got) != 1 || !got[0] {
		t.Errorf("actions received %v, want [true]", got)
	}
	a.failWith(errors.New("not configured"))
	if err := obj.Call(Interface+".SetControlWindows", 0, true).Err; err == nil {
		t.Error("a failing action came back as success over the bus")
	}
}

func TestPropsIncludeWindowsScreen(t *testing.T) {
	props := PropsFromSnapshot(state.Snapshot{WindowsScreen: "4480x1440"})
	if got := props["WindowsScreen"].Value(); got != "4480x1440" {
		t.Errorf("WindowsScreen = %v, want 4480x1440", got)
	}
}

func TestSetWindowsScreenCallsAction(t *testing.T) {
	a := &fakeActions{}
	s := New(state.NewStore(), a)
	if err := s.SetWindowsScreen("4480x1440"); err != nil {
		t.Fatalf("SetWindowsScreen: %v", err)
	}
	a.mu.Lock()
	got := append([]string(nil), a.screenCalls...)
	a.screenErr = errors.New("bad size")
	a.mu.Unlock()
	if len(got) != 1 || got[0] != "4480x1440" {
		t.Errorf("actions received %v, want [4480x1440]", got)
	}
	if err := s.SetWindowsScreen("x"); err == nil || !strings.Contains(err.Error(), "bad size") {
		t.Errorf("SetWindowsScreen error = %v, want the action's", err)
	}
}

func TestSetKeepAwakeReachesTheActions(t *testing.T) {
	f := &fakeActions{}
	s := New(state.NewStore(), f)
	if err := s.SetKeepAwake(true, true, 7); err != nil {
		t.Fatalf("SetKeepAwake: %v", err)
	}
	want := []awakeCall{{true, true, 7}}
	if !reflect.DeepEqual(f.awakeCalls, want) {
		t.Errorf("actions saw %v, want %v", f.awakeCalls, want)
	}
	f.awakeErr = errors.New("minutes out of range")
	if err := s.SetKeepAwake(true, false, 0); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Errorf("SetKeepAwake error = %v, want the action's", err)
	}
}
