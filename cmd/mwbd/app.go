// cmd/mwbd/app.go
package main

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/config"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

// app implements dbus.Actions. It owns the config and the enable flag; the
// connect loop watches both and is woken through kick.
type app struct {
	mu      sync.Mutex
	cfgPath string
	cfg     *config.Config
	enabled bool
	conn    io.Closer

	store *state.Store
	kick  chan struct{}
}

func newApp(cfgPath string, cfg *config.Config, store *state.Store) *app {
	return &app{
		cfgPath: cfgPath,
		cfg:     cfg,
		enabled: cfg != nil,
		store:   store,
		kick:    make(chan struct{}, 1),
	}
}

// snapshot returns a COPY of the current config and the enable flag. It must
// be a copy: connectLoop reads these fields without holding a.mu while
// SetConfig writes them under it.
func (a *app) snapshot() (*config.Config, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg == nil {
		return nil, a.enabled
	}
	c := *a.cfg
	return &c, a.enabled
}

// setConn records the live connection so Disconnect can break the receive loop.
func (a *app) setConn(c io.Closer) {
	a.mu.Lock()
	a.conn = c
	a.mu.Unlock()
}

// closeConn closes the live connection, if any. It is how both Disconnect and
// context cancellation break a ReceiveLoop that is blocked on a read.
func (a *app) closeConn() {
	a.mu.Lock()
	conn := a.conn
	a.conn = nil
	a.mu.Unlock()
	if conn != nil {
		_ = conn.Close() // unblocks ReceiveLoop
	}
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

// Connect starts connecting to the configured host.
func (a *app) Connect() error {
	a.mu.Lock()
	if a.cfg == nil {
		a.mu.Unlock()
		return fmt.Errorf("not configured: call SetConfig first")
	}
	a.enabled = true
	a.mu.Unlock()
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

// SetConfig persists the host and machine name, then reconnects.
func (a *app) SetConfig(host, name string) error {
	if host == "" {
		return fmt.Errorf("host must not be empty")
	}
	a.mu.Lock()
	if a.cfg == nil {
		a.cfg = &config.Config{Port: 15100}
	}
	a.cfg.Host = host
	if name != "" {
		a.cfg.Name = name
	}
	cfg := *a.cfg
	a.enabled = true
	a.mu.Unlock()

	if err := config.Save(a.cfgPath, &cfg); err != nil {
		return err
	}
	a.store.Update(func(s *state.Snapshot) {
		s.Host = cfg.Host
		s.MachineName = cfg.Name
		s.Configured = cfg.SecurityKey() != ""
	})
	// Tear down any live connection to the OLD host so connectLoop redials
	// with the new config instead of continuing to talk to the stale peer.
	a.closeConn()
	a.wake()
	return nil
}
