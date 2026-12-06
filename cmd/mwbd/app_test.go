// cmd/mwbd/app_test.go
package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/config"
	"github.com/mamounalghaslan/plasma-mwb/internal/idle"
	"github.com/mamounalghaslan/plasma-mwb/internal/network"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

// TestDisconnectClearsErrorState locks in finding 2: a user-initiated
// Disconnect must not leave a stale LastError (or any other connected-state
// field) behind, even though closing the connection makes ReceiveLoop return
// a "use of closed network connection" error that connectLoop would
// otherwise be tempted to publish.
func TestDisconnectClearsErrorState(t *testing.T) {
	store := state.NewStore()
	a := newApp("", nil, store)

	store.Update(func(s *state.Snapshot) {
		s.Phase = state.Connected
		s.RemoteName = "DESKTOP-OLD"
		s.ConnectedSince = 12345
		s.Direction = state.DirectionRemoteHere
		s.LastError = "some stale error"
	})

	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect() returned error: %v", err)
	}

	snap := store.Get()
	if snap.Phase != state.Disconnected {
		t.Errorf("Phase = %q, want %q", snap.Phase, state.Disconnected)
	}
	if snap.LastError != "" {
		t.Errorf("LastError = %q, want empty", snap.LastError)
	}
	if snap.RemoteName != "" {
		t.Errorf("RemoteName = %q, want empty", snap.RemoteName)
	}
	if snap.ConnectedSince != 0 {
		t.Errorf("ConnectedSince = %d, want 0", snap.ConnectedSince)
	}
	if snap.Direction != state.DirectionLocal {
		t.Errorf("Direction = %q, want %q", snap.Direction, state.DirectionLocal)
	}
}

// TestDisconnectNilConn asserts Disconnect is safe to call when there is no
// live connection (a.conn is nil) — the common case, e.g. before any
// connection has ever been made.
func TestDisconnectNilConn(t *testing.T) {
	store := state.NewStore()
	a := newApp("", nil, store)

	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect() with nil conn returned error: %v", err)
	}

	snap := store.Get()
	if snap.Phase != state.Disconnected {
		t.Errorf("Phase = %q, want %q", snap.Phase, state.Disconnected)
	}
}

// errCloser is a stand-in for a live connection: it records that Close ran.
type errCloser struct{ closed bool }

func (c *errCloser) Close() error {
	c.closed = true
	return nil
}

// TestSetConnAfterShutdown locks in finding 1: once shutdown() has latched,
// a dial that completed during the shutdown window must not be adopted. If
// setConn stored it anyway, ReceiveLoop would block on it forever and SIGTERM
// would escalate to SIGKILL.
func TestSetConnAfterShutdown(t *testing.T) {
	a := newApp("", nil, state.NewStore())

	a.shutdown()

	c := &errCloser{}
	if a.setConn(c) {
		t.Errorf("setConn() = true after shutdown(), want false")
	}
	if !c.closed {
		t.Errorf("setConn() did not close the rejected connection")
	}
	a.mu.Lock()
	stored := a.conn
	a.mu.Unlock()
	if stored != nil {
		t.Errorf("a.conn = %v after a rejected setConn, want nil", stored)
	}
}

// TestShutdownClosesLiveConn asserts the other half of finding 1: an
// already-established connection is closed, which is what unblocks ReceiveLoop.
func TestShutdownClosesLiveConn(t *testing.T) {
	a := newApp("", nil, state.NewStore())

	c := &errCloser{}
	if !a.setConn(c) {
		t.Fatalf("setConn() = false before shutdown, want true")
	}
	a.shutdown()
	if !c.closed {
		t.Errorf("shutdown() did not close the live connection")
	}
	if a.setConn(&errCloser{}) {
		t.Errorf("setConn() = true after shutdown(), want false")
	}
}

// TestSetConfigBumpsGeneration locks in finding 2: connectLoop compares the
// generation it captured before dialling against the current one, so a
// SetConfig issued mid-dial must be visible as a change. Without the bump the
// daemon stays pinned to the old host.
func TestSetConfigBumpsGeneration(t *testing.T) {
	store := state.NewStore()
	a := newApp(filepath.Join(t.TempDir(), "config.toml"), nil, store)

	_, _, gen0 := a.snapshot()

	if err := a.SetConfig("192.168.1.10", "linux"); err != nil {
		t.Fatalf("SetConfig() returned error: %v", err)
	}
	cfg, enabled, gen1 := a.snapshot()
	if gen1 == gen0 {
		t.Errorf("generation unchanged after SetConfig: %d", gen1)
	}
	if !enabled {
		t.Errorf("enabled = false after SetConfig, want true")
	}
	if cfg == nil || cfg.Host != "192.168.1.10" {
		t.Errorf("cfg = %+v, want host 192.168.1.10", cfg)
	}

	if err := a.SetConfig("192.168.1.11", "linux"); err != nil {
		t.Fatalf("second SetConfig() returned error: %v", err)
	}
	if _, _, gen2 := a.snapshot(); gen2 == gen1 {
		t.Errorf("generation unchanged after the second SetConfig: %d", gen2)
	}
}

// TestSetConfigWithoutPathDoesNotSave locks in finding 11: --fake runs with an
// empty config path, and must not be able to overwrite the user's real
// config.toml through a D-Bus SetConfig.
func TestSetConfigWithoutPathDoesNotSave(t *testing.T) {
	store := state.NewStore()
	a := newApp("", nil, store)

	if err := a.SetConfig("192.168.1.10", "linux"); err == nil {
		t.Fatalf("SetConfig() with an empty cfgPath returned nil, want an error")
	}

	cfg, _, gen := a.snapshot()
	if cfg != nil {
		t.Errorf("cfg = %+v after a refused SetConfig, want nil", cfg)
	}
	if gen != 0 {
		t.Errorf("generation = %d after a refused SetConfig, want 0", gen)
	}
	if snap := store.Get(); snap.Host != "" {
		t.Errorf("Host = %q after a refused SetConfig, want empty", snap.Host)
	}
}

// TestSetConfigWritesConfigFile asserts the happy path still persists, so the
// finding 11 guard cannot be satisfied by simply never saving.
func TestSetConfigWritesConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	a := newApp(path, nil, state.NewStore())

	if err := a.SetConfig("192.168.1.10", "linux"); err != nil {
		t.Fatalf("SetConfig() returned error: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("config was not written to %s: %v", path, err)
	}
}

// TestConnectRequestsBackoffReset locks in finding 10: Connect is specified as
// "idempotent; resets backoff", and hands that request to connectLoop through
// the resetBackoff flag.
func TestConnectRequestsBackoffReset(t *testing.T) {
	store := state.NewStore()
	a := newApp(filepath.Join(t.TempDir(), "config.toml"), nil, store)

	if err := a.Connect(); err == nil {
		t.Fatalf("Connect() without a config returned nil, want an error")
	}
	if a.resetBackoff.Load() {
		t.Errorf("resetBackoff set by a Connect that failed")
	}

	if err := a.SetConfig("192.168.1.10", "linux"); err != nil {
		t.Fatalf("SetConfig() returned error: %v", err)
	}
	if err := a.Connect(); err != nil {
		t.Fatalf("Connect() returned error: %v", err)
	}
	if !a.resetBackoff.CompareAndSwap(true, false) {
		t.Errorf("Connect() did not request a backoff reset")
	}
	if a.resetBackoff.Load() {
		t.Errorf("resetBackoff still set after connectLoop cleared it")
	}
}

// TestSelfClosedFlag locks in finding 3: a teardown caused by our own
// closeConn (Disconnect or SetConfig) must be distinguishable from a peer
// error, so connectLoop does not publish "use of closed network connection"
// as a fault. The flag is read-and-cleared, so a later genuine error surfaces.
func TestSelfClosedFlag(t *testing.T) {
	a := newApp(filepath.Join(t.TempDir(), "config.toml"), nil, state.NewStore())

	if a.takeSelfClosed() {
		t.Errorf("takeSelfClosed() = true on a fresh app, want false")
	}

	// No live connection: nothing was torn down, so nothing to excuse.
	a.closeConn()
	if a.takeSelfClosed() {
		t.Errorf("takeSelfClosed() = true after closeConn with a nil conn")
	}

	if !a.setConn(&errCloser{}) {
		t.Fatalf("setConn() = false, want true")
	}
	if err := a.SetConfig("192.168.1.10", "linux"); err != nil {
		t.Fatalf("SetConfig() returned error: %v", err)
	}
	if !a.takeSelfClosed() {
		t.Errorf("takeSelfClosed() = false after SetConfig closed a live conn")
	}
	if a.takeSelfClosed() {
		t.Errorf("takeSelfClosed() did not clear the flag")
	}
}

// TestAdoptRejectsAfterDisconnect covers the window between connectLoop
// deciding to keep a freshly dialled connection and actually recording it.
// Disconnect landing there finds a.conn still nil, so it closes nothing; if
// adoption only re-checked the shutdown latch, the loop would go on to inject
// remote input after the user asked it to stop.
func TestAdoptRejectsAfterDisconnect(t *testing.T) {
	a := newApp("", &config.Config{Host: "10.0.0.1", Port: 15100}, state.NewStore())

	_, enabled, gen := a.snapshot()
	if !enabled {
		t.Fatalf("newApp with a config should start enabled")
	}

	// Disconnect runs while the dial is in flight: a.conn is still nil.
	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect() returned error: %v", err)
	}

	c := &errCloser{}
	if a.adopt(c, gen) {
		t.Errorf("adopt() = true after Disconnect(), want false")
	}
	if !c.closed {
		t.Errorf("adopt() did not close the rejected connection")
	}
	a.mu.Lock()
	stored := a.conn
	a.mu.Unlock()
	if stored != nil {
		t.Errorf("a.conn = %v after a rejected adopt, want nil", stored)
	}
}

// TestAdoptRejectsStaleGeneration asserts the same gate closes on a SetConfig
// that retargets the daemon mid-dial, so the connection to the old host is
// dropped rather than used.
func TestAdoptRejectsStaleGeneration(t *testing.T) {
	dir := t.TempDir()
	a := newApp(filepath.Join(dir, "config.toml"),
		&config.Config{Host: "10.0.0.1", Port: 15100}, state.NewStore())

	_, _, gen := a.snapshot()
	if err := a.SetConfig("10.0.0.2", "linux"); err != nil {
		t.Fatalf("SetConfig() returned error: %v", err)
	}

	c := &errCloser{}
	if a.adopt(c, gen) {
		t.Errorf("adopt() = true with a stale generation, want false")
	}
	if !c.closed {
		t.Errorf("adopt() did not close the stale connection")
	}
}

// TestAdoptAcceptsWhenNothingChanged is the control: with no Disconnect,
// SetConfig or shutdown in between, the connection is adopted normally.
func TestAdoptAcceptsWhenNothingChanged(t *testing.T) {
	a := newApp("", &config.Config{Host: "10.0.0.1", Port: 15100}, state.NewStore())

	_, _, gen := a.snapshot()
	c := &errCloser{}
	if !a.adopt(c, gen) {
		t.Fatalf("adopt() = false with nothing changed, want true")
	}
	if c.closed {
		t.Errorf("adopt() closed a connection it accepted")
	}
	a.mu.Lock()
	stored := a.conn
	a.mu.Unlock()
	if stored != c {
		t.Errorf("a.conn = %v, want the adopted connection", stored)
	}
}

// TestPublishConfiguredWithoutAConfig: with no config there is no host, so
// nothing can be configured — and there is no reason to ask KWallet either.
func TestPublishConfiguredWithoutAConfig(t *testing.T) {
	store := state.NewStore()
	store.Update(func(s *state.Snapshot) { s.Configured = true })
	a := newApp("", nil, store)

	a.publishConfigured()

	if store.Get().Configured {
		t.Error("Configured = true with no config at all, want false")
	}
}

// TestPublishConfiguredNeedsAHostAndAKey covers the rule itself. It is the
// single implementation behind SetConfig, SetSecurityKey and ClearSecurityKey,
// the last two of which used to leave Configured untouched: a key set from the
// widget onto an already-hosted config left the applet insisting the user had
// not configured anything while the daemon was connected.
//
// MWB_SECURITY_KEY is set so the key resolves from the environment: the test
// must not depend on — or write to — the developer's real wallet.
func TestPublishConfiguredNeedsAHostAndAKey(t *testing.T) {
	t.Setenv("MWB_SECURITY_KEY", "placeholder")

	store := state.NewStore()
	a := newApp("", &config.Config{Host: "10.0.0.5", Name: "linux"}, store)
	a.publishConfigured()
	if !store.Get().Configured {
		t.Error("Configured = false with both a host and a key, want true")
	}

	noHost := state.NewStore()
	b := newApp("", &config.Config{Name: "linux"}, noHost)
	b.publishConfigured()
	if noHost.Get().Configured {
		t.Error("Configured = true with a key but no host, want false")
	}
}

// TestSetConfigOnAFreshConfigKeepsAName covers the first-run path: no
// config.toml exists, so SetConfig builds the config itself. localName() only
// guards the nil-cfg case, so a config constructed here with a zero Name
// escaped every guard and reached the wire.
//
// An empty name is not cosmetic. MWB matches switch targets by machine name,
// so matrix.slotOf("") never hits and edge switching silently degrades to the
// heuristic. It also persists, so the damage outlives the session that caused
// it — and the widget's own first save is exactly this call, since the name
// field starts empty when the daemon has no config to report.
func TestSetConfigOnAFreshConfigKeepsAName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	store := state.NewStore()
	a := newApp(path, nil, store)

	if err := a.SetConfig("192.168.1.10", ""); err != nil {
		t.Fatalf("SetConfig() returned error: %v", err)
	}

	if got := store.Get().MachineName; got == "" {
		t.Error("MachineName is empty after SetConfig on a fresh config, want a default")
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if cfg.Name == "" {
		t.Errorf("persisted name is empty, want %q", config.DefaultName())
	}
	if cfg.Name != config.DefaultName() {
		t.Errorf("persisted name = %q, want %q", cfg.Name, config.DefaultName())
	}
}

func TestNewAppStartsDisabledWhenAutoConnectIsOff(t *testing.T) {
	off := false
	a := newApp("", &config.Config{Host: "10.0.0.5", AutoConnect: &off}, state.NewStore())
	if _, enabled, _ := a.snapshot(); enabled {
		t.Error("app is enabled on start despite autoconnect = false")
	}
}

func TestNewAppStartsEnabledByDefault(t *testing.T) {
	a := newApp("", &config.Config{Host: "10.0.0.5"}, state.NewStore())
	if _, enabled, _ := a.snapshot(); !enabled {
		t.Error("app is disabled on start with no autoconnect setting")
	}
}

// The published direction names are state's constants, and the network
// package's String() is what they must keep matching: the applet switches on
// these exact strings.
func TestDirectionStateMatchesNetwork(t *testing.T) {
	for _, d := range []network.Direction{network.DirLocal, network.DirRemoteHere, network.DirHereRemote} {
		if got := directionState(d); got != d.String() {
			t.Errorf("directionState(%v) = %q, want %q", d, got, d.String())
		}
	}
	if directionState(network.DirRemoteHere) != state.DirectionRemoteHere ||
		directionState(network.DirHereRemote) != state.DirectionHereRemote ||
		directionState(network.DirLocal) != state.DirectionLocal {
		t.Error("directionState does not match the state package constants")
	}
}

// The applet's checkbox must show the saved choice from the first property
// read, before anyone has toggled anything.
func TestNewAppPublishesControlWindowsFromConfig(t *testing.T) {
	for _, on := range []bool{true, false} {
		store := state.NewStore()
		newApp("", &config.Config{Host: "h", ControlWindows: on}, store)
		if got := store.Get().ControlWindows; got != on {
			t.Errorf("config control_windows = %v: snapshot has %v", on, got)
		}
	}
}

// In --fake mode SetControlWindows flips the published property so the applet
// can be developed, and touches nothing else: no config file, no capture
// runner (there is none).
func TestSetControlWindowsInFakeModeOnlyFlipsTheSnapshot(t *testing.T) {
	store := state.NewStore()
	a := newApp("", nil, store)
	a.fake = true

	if err := a.SetControlWindows(true); err != nil {
		t.Fatalf("SetControlWindows(true) in --fake mode: %v", err)
	}
	if !store.Get().ControlWindows {
		t.Error("ControlWindows not published in --fake mode")
	}
	if err := a.SetControlWindows(false); err != nil {
		t.Fatalf("SetControlWindows(false) in --fake mode: %v", err)
	}
	if store.Get().ControlWindows {
		t.Error("ControlWindows still set after turning it off in --fake mode")
	}
}

func TestSetKeepAwakeRejectsBadMinutes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	store := state.NewStore()
	a := newApp(path, &config.Config{Host: "h", Name: "n"}, store)
	for _, m := range []uint32{0, 61} {
		err := a.SetKeepAwake(true, false, m)
		if err == nil || !strings.Contains(err.Error(), "1 to 60") {
			t.Errorf("SetKeepAwake(minutes=%d) error = %v, want one mentioning 1 to 60", m, err)
		}
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("config written for rejected minutes")
	}
	if store.Get().KeepAwake {
		t.Error("KeepAwake published for rejected minutes")
	}
	if a.cfg.KeepWindowsAwake {
		t.Error("config changed for rejected minutes")
	}
}

func TestSetKeepAwakeRefusedWithoutAConfig(t *testing.T) {
	a := newApp(filepath.Join(t.TempDir(), "config.toml"), nil, state.NewStore())
	if err := a.SetKeepAwake(true, false, 1); err == nil {
		t.Error("SetKeepAwake succeeded with no config")
	}
	b := newApp("", &config.Config{Host: "h"}, state.NewStore())
	if err := b.SetKeepAwake(true, false, 1); err == nil {
		t.Error("SetKeepAwake succeeded with nowhere to persist")
	}
}

func TestSetKeepAwakePersistsAndPublishes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	store := state.NewStore()
	a := newApp(path, &config.Config{Host: "h", Name: "n"}, store)

	if err := a.SetKeepAwake(true, false, 3); err != nil {
		t.Fatalf("SetKeepAwake: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.KeepWindowsAwake || cfg.KeepAwakeMinutes != 3 || cfg.KeepAwakeMatchLock {
		t.Errorf("persisted config = %+v, want keep awake on, 3 minutes, match lock off", cfg)
	}
	snap := store.Get()
	if !snap.KeepAwake || snap.KeepAwakeMinutes != 3 || snap.KeepAwakeMatchLock {
		t.Errorf("snapshot = %+v, want keep awake on, 3 minutes, match lock off", snap)
	}
	if got := a.awakeSettings(); got != (awakeSettings{Enabled: true, Minutes: 3}) {
		t.Errorf("awakeSettings = %+v", got)
	}
	if snap.LastError != "" || snap.Phase != state.Disconnected {
		t.Errorf("SetKeepAwake touched LastError/Phase: %+v", snap)
	}
}

func TestSetKeepAwakeFakeModeOnlyPublishes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	store := state.NewStore()
	a := newApp(path, nil, store)
	a.fake = true

	if err := a.SetKeepAwake(true, true, 9); err != nil {
		t.Fatalf("SetKeepAwake in --fake mode: %v", err)
	}
	snap := store.Get()
	if !snap.KeepAwake || !snap.KeepAwakeMatchLock || snap.KeepAwakeMinutes != 9 {
		t.Errorf("snapshot = %+v, want the call's values", snap)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("config file written in --fake mode")
	}
}

// With no config (first run, --fake) the published interval is the default,
// not 0, and so is the runner's.
func TestKeepAwakeMinutesDefaultsWithoutAConfig(t *testing.T) {
	store := state.NewStore()
	a := newApp("", nil, store)
	a.fake = true
	if got := store.Get().KeepAwakeMinutes; got != config.DefaultKeepAwakeMinutes {
		t.Errorf("published KeepAwakeMinutes = %d with no config, want %d", got, config.DefaultKeepAwakeMinutes)
	}
	if got := a.awakeSettings().Minutes; got != config.DefaultKeepAwakeMinutes {
		t.Errorf("awakeSettings().Minutes = %d with no config, want %d", got, config.DefaultKeepAwakeMinutes)
	}
}

// First run: SetConfig builds the config itself, so it must carry the default
// interval that Load would have filled in.
func TestSetConfigOnAFreshConfigKeepsTheKeepAwakeDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	store := state.NewStore()
	a := newApp(path, nil, store)
	if err := a.SetConfig("192.168.1.10", ""); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	if got := a.awakeSettings().Minutes; got != config.DefaultKeepAwakeMinutes {
		t.Errorf("awakeSettings().Minutes = %d after first-run SetConfig, want %d", got, config.DefaultKeepAwakeMinutes)
	}
	if got := store.Get().KeepAwakeMinutes; got != config.DefaultKeepAwakeMinutes {
		t.Errorf("published KeepAwakeMinutes = %d, want %d", got, config.DefaultKeepAwakeMinutes)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.KeepAwakeMinutes != config.DefaultKeepAwakeMinutes {
		t.Errorf("persisted minutes = %d, want %d", cfg.KeepAwakeMinutes, config.DefaultKeepAwakeMinutes)
	}
}

// A config that was not read from a file can carry no interval; the runner
// still gets one in range.
func TestAwakeSettingsNeverReturnsAnOutOfRangeInterval(t *testing.T) {
	a := newApp("", &config.Config{Host: "h"}, state.NewStore())
	if got := a.awakeSettings().Minutes; got != config.DefaultKeepAwakeMinutes {
		t.Errorf("Minutes = %d for a config without one, want %d", got, config.DefaultKeepAwakeMinutes)
	}
}

func TestFakeTimelineShowsKeepingAwakeWhileRemoteHere(t *testing.T) {
	store := state.NewStore()
	seen := false
	for _, step := range fakeTimeline() {
		store.Update(step)
		snap := store.Get()
		if want := snap.Direction == state.DirectionRemoteHere; snap.KeepingAwake != want {
			t.Fatalf("KeepingAwake = %v with Direction %q, want %v", snap.KeepingAwake, snap.Direction, want)
		}
		seen = seen || snap.KeepingAwake
	}
	if !seen {
		t.Error("KeepingAwake never set during the lap")
	}
}

// The --fake lap shows all three directions in the order the applet is
// checked against, a reverse-control error, and a return to local.
func TestFakeTimelineCyclesThroughTheDirections(t *testing.T) {
	store := state.NewStore()
	var dirs []string
	var captureErrs []string
	steps := fakeTimeline()
	for lap := 0; lap < len(fakeCaptureErrors); lap++ {
		for _, step := range steps {
			store.Update(step)
			snap := store.Get()
			if len(dirs) == 0 || dirs[len(dirs)-1] != snap.Direction {
				dirs = append(dirs, snap.Direction)
			}
			if strings.HasPrefix(snap.LastError, "capture:") {
				captureErrs = append(captureErrs, snap.LastError)
			}
		}
	}
	first := []string{"local", "remote-here", "local", "here-remote", "local"}
	for i, want := range first {
		if i >= len(dirs) || dirs[i] != want {
			t.Fatalf("directions = %v, want a lap starting %v", dirs, first)
		}
	}
	if len(captureErrs) != len(fakeCaptureErrors) {
		t.Errorf("saw %d capture errors over %d laps, want one per lap: %v",
			len(captureErrs), len(fakeCaptureErrors), captureErrs)
	}
	for i, e := range captureErrs {
		if e != fakeCaptureErrors[i] {
			t.Errorf("lap %d capture error = %q, want %q", i, e, fakeCaptureErrors[i])
		}
	}
}

// Shutdown stops the keep-awake runner, and waits for its watchers to be
// gone, before the ByeBye goes out and the connection closes.
func TestShutdownStopsAwakeBeforeByeBye(t *testing.T) {
	var (
		mu  sync.Mutex
		log []string
	)
	note := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, s)
	}
	peer := &fakePeer{mirror: func(s string) { note(s) }}
	started := make(chan struct{})
	stopping := make(chan struct{})
	release := make(chan struct{})
	deps := awakeDeps{
		watchIdle: func(ctx context.Context, _ chan<- idle.Event) error {
			close(started)
			<-ctx.Done()
			close(stopping)
			<-release // a watcher that is slow to wind down
			note("watcher stopped")
			return nil
		},
		watchLock: func(ctx context.Context, _ chan<- bool) error {
			<-ctx.Done()
			return nil
		},
		readLock: func() (localLock, error) { return localLock{}, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := state.NewStore()
	a := newApp("", nil, store)
	a.setAwake(newAwakeRunner(ctx, store, deps, awakeSettings{Enabled: true, Minutes: 1}))
	if !a.setConn(peer) {
		t.Fatal("setConn refused the connection")
	}
	<-started

	done := make(chan struct{})
	go func() {
		defer close(done)
		a.closeOnCancel(ctx)
	}()
	cancel()
	<-stopping
	time.Sleep(50 * time.Millisecond)
	if o := peer.order(); len(o) != 0 {
		t.Fatalf("peer saw %v while a watcher was still running", o)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish")
	}

	mu.Lock()
	defer mu.Unlock()
	if want := []string{"watcher stopped", "ByeBye"}; !slices.Equal(log, want) {
		t.Errorf("order = %v, want %v", log, want)
	}
	if o := peer.order(); !slices.Equal(o, []string{"ByeBye", "close"}) {
		t.Errorf("peer saw %v, want ByeBye then close", o)
	}
}

// runnerSettings reads the settings the keep-awake runner is working with.
func runnerSettings(r *awakeRunner) awakeSettings {
	var got awakeSettings
	r.do(func() { got = r.settings })
	return got
}

// A SetKeepAwake that arrives after the runner was built from the config but
// before it is installed has no runner to tell. Installing re-applies the
// config, so a disable in that window is not lost.
func TestSetKeepAwakeBeforeInstallIsNotLost(t *testing.T) {
	store := state.NewStore()
	path := filepath.Join(t.TempDir(), "config.toml")
	a := newApp(path, &config.Config{Host: "h", Name: "n", KeepWindowsAwake: true, KeepAwakeMinutes: 5}, store)
	stale := a.awakeSettings()
	if !stale.Enabled {
		t.Fatal("setup: expected keep awake to start enabled")
	}
	h := newAwakeHarness(t, stale) // the runner as main builds it

	if err := a.SetKeepAwake(false, false, 5); err != nil { // nobody to tell yet
		t.Fatalf("SetKeepAwake: %v", err)
	}
	a.installAwake(h.r)

	if got := runnerSettings(h.r); got.Enabled {
		t.Errorf("runner settings = %+v after install, want keep awake off", got)
	}
	h.r.connected(awakePeer{conn: h.sender, id: 42, name: "fedora"})
	h.advance(30 * time.Second)
	h.wantSends(0)
}

// Calls that run at the same moment leave the runner with the settings the
// config and the published properties ended on, whichever call ran last.
func TestSetKeepAwakeConcurrentCallsLeaveTheLatestSettings(t *testing.T) {
	store := state.NewStore()
	path := filepath.Join(t.TempDir(), "config.toml")
	a := newApp(path, &config.Config{Host: "h", Name: "n"}, store)
	h := newAwakeHarness(t, a.awakeSettings())
	a.installAwake(h.r)
	// Every enable starts watchers that announce themselves; nobody is
	// listening in this test, so take the announcements off the channels
	// rather than let the buffer fill and hold a watcher up.
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-h.idleCalls:
			case <-h.lockCalls:
			case <-stop:
				return
			}
		}
	}()

	for round := 0; round < 40; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// Odd calls enable, even calls disable.
				if err := a.SetKeepAwake(i%2 == 1, false, uint32(1+i)); err != nil {
					t.Errorf("SetKeepAwake: %v", err)
				}
			}()
		}
		wg.Wait()

		want := a.awakeSettings()
		if got := runnerSettings(h.r); got != want {
			t.Fatalf("round %d: runner settings = %+v, config = %+v", round, got, want)
		}
		snap := store.Get()
		if snap.KeepAwake != want.Enabled || snap.KeepAwakeMinutes != uint32(want.Minutes) {
			t.Fatalf("round %d: published %v/%d, config = %+v", round, snap.KeepAwake, snap.KeepAwakeMinutes, want)
		}
	}
}
