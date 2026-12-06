// cmd/mwbd/app.go
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/config"
	"github.com/mamounalghaslan/plasma-mwb/internal/network"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
	"github.com/mamounalghaslan/plasma-mwb/internal/secrets"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

// app implements dbus.Actions. It owns the config and the enable flag; the
// connect loop watches both and is woken through kick.
type app struct {
	mu      sync.Mutex
	cfg     *config.Config
	enabled bool
	conn    io.Closer
	// closed latches once the daemon is shutting down, so a dial that
	// completes during the shutdown window is not adopted.
	closed bool
	// gen counts config changes. connectLoop captures it before dialling and
	// re-checks it afterwards, so a SetConfig issued mid-dial cannot leave the
	// daemon pinned to the old host.
	gen int
	// selfClosed records that the read error connectLoop is about to see was
	// caused by our own closeConn (Disconnect or SetConfig), not by the peer.
	selfClosed bool

	// resetBackoff asks connectLoop to restart the retry schedule. Connect is
	// specified as "idempotent; resets backoff", and the backoff itself lives
	// in the loop goroutine, so this flag is the handoff.
	resetBackoff atomic.Bool

	// capture is the reverse-control runner, nil in --fake mode and until
	// run() has built it. Guarded by mu: D-Bus calls can arrive first.
	capture *captureRunner

	// awake is the keep-Windows-awake runner, nil in --fake mode and until
	// run() has built it. Guarded by mu, like capture.
	awake *awakeRunner

	// awakeMu serialises SetKeepAwake from the config change through the
	// runner's settings and the published properties, and installing the
	// runner at startup, so the runner always ends up with the latest
	// settings. Lock order: awakeMu before mu.
	awakeMu sync.Mutex

	// fake is set before the service is exported and never changes: in --fake
	// mode there is no config file and no capture runner.
	fake bool

	// cfgPath is immutable after newApp, so it is read without a.mu. An empty
	// path means "do not persist" (--fake mode).
	cfgPath string
	// saveMu serialises writes of config.toml. SetConfig, SetControlWindows
	// and the capture runner's token save run on different goroutines, and
	// two interleaved truncate-and-write passes would corrupt the file.
	saveMu sync.Mutex

	store *state.Store
	kick  chan struct{}

	// after is time.After; tests substitute a fake clock.
	after func(time.Duration) <-chan time.Time
}

func newApp(cfgPath string, cfg *config.Config, store *state.Store) *app {
	// The applet's checkbox reads this property before anything has toggled
	// it, so it must start out as the saved choice.
	on := cfg != nil && cfg.ControlWindows
	screen := ""
	if cfg != nil {
		screen = cfg.WindowsScreen
	}
	// The keep-awake settings are seeded here too, with the default idle time
	// when there is no config (first run, --fake), so the property is never 0.
	awake := awakeSettingsFrom(cfg)
	store.Update(func(s *state.Snapshot) {
		s.ControlWindows, s.WindowsScreen = on, screen
		s.KeepAwake, s.KeepAwakeMatchLock = awake.Enabled, awake.MatchLock
		s.KeepAwakeMinutes = uint32(awake.Minutes)
	})
	return &app{
		cfgPath: cfgPath,
		cfg:     cfg,
		enabled: cfg != nil && cfg.ConnectOnStart(),
		store:   store,
		kick:    make(chan struct{}, 1),
		after:   time.After,
	}
}

// snapshot returns a COPY of the current config, the enable flag, and the
// config generation. It must be a copy: connectLoop reads these fields without
// holding a.mu while SetConfig writes them under it.
func (a *app) snapshot() (*config.Config, bool, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg == nil {
		return nil, a.enabled, a.gen
	}
	c := *a.cfg
	return &c, a.enabled, a.gen
}

// shutdown marks the daemon as stopping and closes any live connection. After
// it runs, setConn refuses to adopt a connection that completed during the
// shutdown window, which is what makes SIGTERM effective even when it lands
// mid-dial.
//
// The peer is told with a ByeBye first, so it drops this machine at once
// instead of waiting for the heartbeat to time out — which matters most when
// this machine was driving it.
func (a *app) shutdown() {
	a.mu.Lock()
	a.closed = true
	conn := a.conn
	a.conn = nil
	a.mu.Unlock()
	if conn != nil {
		a.sayByeBye(conn)
		_ = conn.Close()
	}
}

// closeOnCancel runs shutdown when the root context ends. Without it, a
// ReceiveLoop blocked on a read never notices cancellation, and systemctl
// --user stop hangs until systemd SIGKILLs the process.
//
// Reverse control is torn down first, while the connection is still live:
// if this machine was driving the peer, the key-ups and HideMouse that hand
// it back must go out before the ByeBye and the close.
func (a *app) closeOnCancel(ctx context.Context) {
	<-ctx.Done()
	a.captureRunner().shutdown()
	// Keep-awake sends nothing after this returns, and its watchers are gone.
	a.awakeRunner().shutdown()
	a.shutdown()
}

// byeByeWait bounds how long shutdown waits for the ByeBye to go out.
const byeByeWait = 500 * time.Millisecond

// sayByeBye sends MWB's ByeBye (broadcast) on c if it can carry packets.
//
// It must never stand between shutdown and the close. A writer wedged in a
// send (the peer stopped reading) holds the connection's send lock until its
// write deadline, longer than byeByeWait, so the ByeBye would queue behind
// it, and closing the socket frees that writer at once. So the ByeBye is sent from its
// own goroutine and given byeByeWait; the caller closes either way, which
// also ends a ByeBye still stuck.
func (a *app) sayByeBye(c io.Closer) {
	p, ok := c.(network.PeerConn)
	if !ok {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pkt := &protocol.Packet{Type: protocol.ByeBye, Src: p.LocalMachineID(), Des: protocol.IDAll}
		if err := p.SendPacket(pkt); err != nil {
			slog.Debug("ByeBye not sent; the link is already down", "err", err)
		}
	}()
	select {
	case <-done:
	case <-a.after(byeByeWait):
		slog.Warn("ByeBye did not go out in time; closing the connection anyway")
	}
}

// setConn records the live connection so Disconnect can break the receive loop.
// It reports false — and closes c itself — when the daemon is already shutting
// down, so a dial that completed during shutdown is not adopted.
func (a *app) setConn(c io.Closer) bool {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		if c != nil {
			_ = c.Close()
		}
		return false
	}
	a.conn = c
	a.mu.Unlock()
	return true
}

// adopt records c as the live connection, but only if the daemon still wants
// it: not shutting down, still enabled, and the config generation unchanged
// since the dial began. It reports false — and closes c itself — otherwise.
//
// All three checks happen under the same lock that Disconnect, SetConfig and
// shutdown take. Testing them separately before calling setConn would leave a
// window in which a Disconnect sees a.conn still nil (so it closes nothing) and
// the loop then adopts the connection regardless, leaving the daemon injecting
// remote input after the user asked it to stop.
func (a *app) adopt(c io.Closer, gen int) bool {
	a.mu.Lock()
	if a.closed || !a.enabled || a.gen != gen {
		a.mu.Unlock()
		if c != nil {
			_ = c.Close()
		}
		return false
	}
	a.conn = c
	a.mu.Unlock()
	return true
}

// closeConn closes the live connection, if any. It is how both Disconnect and
// SetConfig break a ReceiveLoop that is blocked on a read. It flags the
// resulting read error as self-inflicted so connectLoop does not publish it as
// a peer error.
func (a *app) closeConn() {
	a.mu.Lock()
	conn := a.conn
	a.conn = nil
	if conn != nil {
		a.selfClosed = true
	}
	a.mu.Unlock()
	if conn != nil {
		_ = conn.Close() // unblocks ReceiveLoop
	}
}

// takeSelfClosed reports whether the last teardown was ours, and clears the
// flag so the next read error is judged on its own merits.
func (a *app) takeSelfClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	self := a.selfClosed
	a.selfClosed = false
	return self
}

// wake nudges the connect loop without blocking.
func (a *app) wake() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// sleep waits for d, an early kick, or cancellation. It reports whether the
// loop should keep running.
func (a *app) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-a.kick:
		return true
	case <-t.C:
		return true
	}
}

// waitForKick blocks until Connect or SetConfig wakes the loop, or ctx ends.
func (a *app) waitForKick(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-a.kick:
		return true
	}
}

// Connect starts connecting to the configured host. It is idempotent and
// resets the retry backoff.
func (a *app) Connect() error {
	a.mu.Lock()
	if a.cfg == nil {
		a.mu.Unlock()
		return fmt.Errorf("not configured: call SetConfig first")
	}
	a.enabled = true
	a.mu.Unlock()
	a.resetBackoff.Store(true)
	a.wake()
	return nil
}

// Disconnect drops the link and stops retrying.
func (a *app) Disconnect() error {
	a.mu.Lock()
	a.enabled = false
	a.mu.Unlock()

	a.closeConn()
	a.store.Update(func(s *state.Snapshot) {
		s.Phase = state.Disconnected
		s.RemoteName = ""
		s.ConnectedSince = 0
		s.Direction = state.DirectionLocal
		s.LastError = ""
	})
	a.wake()
	return nil
}

// publishConfigured recomputes the Configured property from the current host
// and whichever key is now resolvable.
//
// Every method that can change the answer must call this. SetConfig always did;
// SetSecurityKey and ClearSecurityKey did not, so the README's own onboarding
// path — a config.toml with a host but no key yet, then a key set from the
// widget — left Configured stuck at false: the widget disabled its own
// Disconnect and "Forget key" buttons and told the user to set a host and key
// while the daemon was fully connected. Clearing the key had the mirror bug.
//
// The key is resolved OUTSIDE store.Update: Update holds its mutex across the
// callback, and securityKey makes a synchronous D-Bus round trip to KWallet.
func (a *app) publishConfigured() {
	cfg, _, _ := a.snapshot()
	if cfg == nil {
		// No host at all, so no key can make this configured — and no reason
		// to ask the wallet.
		a.store.Update(func(s *state.Snapshot) { s.Configured = false })
		return
	}
	key, _ := securityKey(cfg)
	configured := cfg.Host != "" && key != ""
	a.store.Update(func(s *state.Snapshot) { s.Configured = configured })
}

// SetSecurityKey stores the key and retries the connection with it. A key that
// was just corrected is almost always followed by the user expecting a
// connection, so this resets the backoff rather than waiting out the current
// delay.
func (a *app) SetSecurityKey(key string) error {
	w, err := secrets.Open()
	if err != nil {
		return err
	}
	if err := w.Write(key); err != nil {
		return err
	}
	a.publishConfigured()
	return a.Connect()
}

// ClearSecurityKey removes the key and stops trying to connect, since nothing
// can authenticate without it.
func (a *app) ClearSecurityKey() error {
	w, err := secrets.Open()
	if err != nil {
		return err
	}
	if err := w.Clear(); err != nil {
		return err
	}
	// Not unconditionally false: MWB_SECURITY_KEY still overrides the wallet,
	// so a daemon started with one in its environment stays configured.
	a.publishConfigured()
	return a.Disconnect()
}

// SetConfig persists the host and machine name, then reconnects.
func (a *app) SetConfig(host, name string) error {
	if host == "" {
		return fmt.Errorf("host must not be empty")
	}
	// --fake is documented as side-effect-free, and runs with an empty path so
	// an applet under development cannot overwrite the real config.toml.
	if a.cfgPath == "" {
		return fmt.Errorf("no config path: SetConfig is disabled in --fake mode")
	}

	a.mu.Lock()
	if a.cfg == nil {
		// Seed the name, do not leave it zero. localName() covers the nil-cfg
		// case, but the moment SetConfig builds a config this branch owns the
		// fallback, and an empty name is not cosmetic: MWB matches switch
		// targets by name, so matrix.slotOf("") never hits and switching falls
		// back to the edge heuristic. First run is exactly this path -- no
		// config.toml, then the widget sends host with the name field as the
		// daemon reported it.
		a.cfg = &config.Config{Port: 15100, Name: config.DefaultName(), KeepAwakeMinutes: config.DefaultKeepAwakeMinutes}
	}
	a.cfg.Host = host
	if name != "" {
		a.cfg.Name = name
	}
	cfg := *a.cfg
	a.enabled = true
	// Bump before unlocking: an in-flight dial started under the old
	// generation must notice that its config is stale.
	a.gen++
	a.mu.Unlock()

	if err := a.persist(); err != nil {
		return err
	}
	a.store.Update(func(s *state.Snapshot) {
		s.Host = cfg.Host
		s.MachineName = cfg.Name
	})
	// Configured depends on the key as well as the host, and the key may live
	// in the wallet, so it goes through the one function that knows both rules.
	// Reading cfg.SecurityKey() here was a bug -- it sees only the environment
	// variable, so a key that lives in the wallet reported Configured=false and
	// left the widget's Connect button disabled with a perfectly good key set.
	a.publishConfigured()
	// Tear down any live connection to the OLD host so connectLoop redials
	// with the new config instead of continuing to talk to the stale peer.
	a.closeConn()
	a.wake()
	return nil
}

// persist writes the current config. The copy is taken under saveMu, so of
// two racing writers the later one always writes the newer config.
func (a *app) persist() error {
	if a.cfgPath == "" {
		return nil
	}
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	a.mu.Lock()
	if a.cfg == nil {
		a.mu.Unlock()
		return nil
	}
	cfg := *a.cfg
	a.mu.Unlock()
	return config.Save(a.cfgPath, &cfg)
}

// directionState is the published name of a direction.
func directionState(d network.Direction) string {
	switch d {
	case network.DirRemoteHere:
		return state.DirectionRemoteHere
	case network.DirHereRemote:
		return state.DirectionHereRemote
	}
	return state.DirectionLocal
}

// setCapture installs the reverse-control runner.
func (a *app) setCapture(r *captureRunner) {
	a.mu.Lock()
	a.capture = r
	a.mu.Unlock()
}

// setAwake installs the keep-awake runner.
func (a *app) setAwake(r *awakeRunner) {
	a.mu.Lock()
	a.awake = r
	a.mu.Unlock()
}

// installAwake installs the keep-awake runner and brings it up to the current
// config. A SetKeepAwake that landed before the runner was installed changed
// the config but had no runner to tell, so the settings are re-applied under
// awakeMu, which SetKeepAwake also holds.
func (a *app) installAwake(r *awakeRunner) {
	a.awakeMu.Lock()
	defer a.awakeMu.Unlock()
	a.setAwake(r)
	r.setSettings(a.awakeSettings())
}

func (a *app) awakeRunner() *awakeRunner {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.awake
}

// awakeSettings is the keep-awake runner's view of the config.
func (a *app) awakeSettings() awakeSettings {
	a.mu.Lock()
	defer a.mu.Unlock()
	return awakeSettingsFrom(a.cfg)
}

// awakeSettingsFrom reads the keep-awake settings from cfg, which may be nil.
// The idle time is never outside MinKeepAwakeMinutes to MaxKeepAwakeMinutes: a
// config that was not read from a file (first run) has none, and gets the
// default.
func awakeSettingsFrom(cfg *config.Config) awakeSettings {
	if cfg == nil {
		return awakeSettings{Minutes: config.DefaultKeepAwakeMinutes}
	}
	minutes := cfg.KeepAwakeMinutes
	if minutes < config.MinKeepAwakeMinutes || minutes > config.MaxKeepAwakeMinutes {
		minutes = config.DefaultKeepAwakeMinutes
	}
	return awakeSettings{Enabled: cfg.KeepWindowsAwake, MatchLock: cfg.KeepAwakeMatchLock, Minutes: minutes}
}

func (a *app) captureRunner() *captureRunner {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.capture
}

// captureSettings is the runner's view of the config.
func (a *app) captureSettings() captureSettings {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg == nil {
		return captureSettings{}
	}
	return captureSettings{token: a.cfg.CaptureRestoreToken, edge: a.cfg.ControlEdge, peerAspect: a.cfg.PeerAspect()}
}

// saveCaptureToken stores the portal's restore token ("" clears it) and
// persists the config.
func (a *app) saveCaptureToken(token string) error {
	a.mu.Lock()
	if a.cfg == nil {
		a.mu.Unlock()
		return nil
	}
	a.cfg.CaptureRestoreToken = token
	a.mu.Unlock()
	return a.persist()
}

// SetWindowsScreen sets the Windows desktop's size (WIDTHxHEIGHT, or "" for
// the 16:9 default), applies it to a session in progress at once, and
// persists it. An unreadable size is refused, so the widget can say why.
func (a *app) SetWindowsScreen(size string) error {
	size = strings.TrimSpace(size)
	if size != "" {
		if _, _, err := config.ParseScreenSize(size); err != nil {
			return err
		}
	}
	if a.fake {
		a.store.Update(func(s *state.Snapshot) { s.WindowsScreen = size })
		return nil
	}
	if a.cfgPath == "" {
		return fmt.Errorf("no config path: SetWindowsScreen is disabled in --fake mode")
	}
	a.mu.Lock()
	if a.cfg == nil {
		a.mu.Unlock()
		return fmt.Errorf("not configured: call SetConfig first")
	}
	a.cfg.WindowsScreen = size
	aspect := a.cfg.PeerAspect()
	a.mu.Unlock()

	a.captureRunner().setPeerAspect(aspect)
	a.store.Update(func(s *state.Snapshot) { s.WindowsScreen = size })
	return a.persist()
}

// SetControlWindows turns reverse control on or off and persists the choice.
// Off returns once the capture session is closed; on starts one if a peer is
// connected. Setting it on while it already is retries a session that failed
// or whose permission was refused.
//
// In --fake mode only the published property flips, so the applet can be
// developed: nothing is written and no session is started.
func (a *app) SetControlWindows(on bool) error {
	if a.fake {
		a.store.Update(func(s *state.Snapshot) { s.ControlWindows = on })
		return nil
	}
	if a.cfgPath == "" {
		return fmt.Errorf("no config path: SetControlWindows is disabled in --fake mode")
	}
	a.mu.Lock()
	if a.cfg == nil {
		a.mu.Unlock()
		return fmt.Errorf("not configured: call SetConfig first")
	}
	a.cfg.ControlWindows = on
	a.mu.Unlock()

	a.captureRunner().setEnabled(on)
	a.store.Update(func(s *state.Snapshot) { s.ControlWindows = on })
	return a.persist()
}

// SetKeepAwake turns keep-Windows-awake on or off, sets whether it follows
// this machine's lock timeout, and sets the idle time in minutes (how long
// the user may be idle before Awake stops), then persists them. The idle time
// must be MinKeepAwakeMinutes to MaxKeepAwakeMinutes.
//
// In --fake mode only the published properties change: nothing is written.
func (a *app) SetKeepAwake(enabled, matchLock bool, minutes uint32) error {
	if minutes < config.MinKeepAwakeMinutes || minutes > config.MaxKeepAwakeMinutes {
		return fmt.Errorf("keep-awake idle time must be %d to %d minutes, got %d",
			config.MinKeepAwakeMinutes, config.MaxKeepAwakeMinutes, minutes)
	}
	publish := func() {
		a.store.Update(func(s *state.Snapshot) {
			s.KeepAwake, s.KeepAwakeMatchLock, s.KeepAwakeMinutes = enabled, matchLock, minutes
		})
	}
	if a.fake {
		publish()
		return nil
	}
	if a.cfgPath == "" {
		return fmt.Errorf("no config path: SetKeepAwake is disabled in --fake mode")
	}
	// Held to the end of publish, so two calls cannot leave the runner with
	// the older of their settings.
	a.awakeMu.Lock()
	defer a.awakeMu.Unlock()
	a.mu.Lock()
	if a.cfg == nil {
		a.mu.Unlock()
		return fmt.Errorf("not configured: call SetConfig first")
	}
	a.cfg.KeepWindowsAwake = enabled
	a.cfg.KeepAwakeMatchLock = matchLock
	a.cfg.KeepAwakeMinutes = int(minutes)
	a.mu.Unlock()

	a.awakeRunner().setSettings(awakeSettings{Enabled: enabled, MatchLock: matchLock, Minutes: int(minutes)})
	publish()
	return a.persist()
}
