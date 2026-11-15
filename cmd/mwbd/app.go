// cmd/mwbd/app.go
package main

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/config"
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

	// cfgPath is immutable after newApp, so it is read without a.mu. An empty
	// path means "do not persist" (--fake mode).
	cfgPath string

	store *state.Store
	kick  chan struct{}
}

func newApp(cfgPath string, cfg *config.Config, store *state.Store) *app {
	return &app{
		cfgPath: cfgPath,
		cfg:     cfg,
		enabled: cfg != nil && cfg.ConnectOnStart(),
		store:   store,
		kick:    make(chan struct{}, 1),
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
func (a *app) shutdown() {
	a.mu.Lock()
	a.closed = true
	conn := a.conn
	a.conn = nil
	a.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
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
		s.HasFocus = false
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
		a.cfg = &config.Config{Port: 15100, Name: config.DefaultName()}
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

	if err := config.Save(a.cfgPath, &cfg); err != nil {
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
