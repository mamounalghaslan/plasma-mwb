// cmd/mwbd/main.go
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	godbus "github.com/godbus/dbus/v5"

	"github.com/mamounalghaslan/plasma-mwb/internal/config"
	mwbdbus "github.com/mamounalghaslan/plasma-mwb/internal/dbus"
	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/network"
	"github.com/mamounalghaslan/plasma-mwb/internal/notify"
	"github.com/mamounalghaslan/plasma-mwb/internal/secrets"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

// securityKey resolves the MWB security key.
//
// The environment wins so that the systemd unit's EnvironmentFile and ad-hoc
// test runs keep working without touching the wallet. Otherwise it comes from
// KWallet, which is the only place a key set through the applet is ever
// written. There is no config.toml path: internal/config rejects a file that
// contains a key.
func securityKey(cfg *config.Config) (string, error) {
	if k := cfg.SecurityKey(); k != "" {
		return k, nil
	}
	w, err := secrets.Open()
	if err != nil {
		return "", fmt.Errorf("kwallet unavailable: %w", err)
	}
	k, err := w.Read()
	if errors.Is(err, secrets.ErrNoKey) {
		return "", errors.New("no security key set; set one from the widget's settings")
	}
	if err != nil {
		return "", err
	}
	return k, nil
}

// localName is the name this machine answers to before any connection has been
// made. cfg is nil until the applet calls SetConfig, which is the documented
// "no config.toml yet" start-up path — dereferencing it here crashed the daemon
// milliseconds after it exported its D-Bus service, and with the unit's
// StartLimitBurst=3 systemd then gave up on it entirely.
//
// The fallback is config.DefaultName so that a daemon with no config file
// introduces itself exactly as one whose config file omits `name` does.
func localName(cfg *config.Config) string {
	if cfg == nil {
		return config.DefaultName()
	}
	return cfg.Name
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "", "path to config.toml (default ~/.config/plasma-mwb/config.toml)")
	fake := flag.Bool("fake", false, "publish synthetic state on D-Bus; no network, no uinput")
	probe := flag.Bool("probe-uinput", false, "create the virtual devices, report, and exit")
	probeCap := flag.String("probe-capture", "", "open an input-capture session, arm the given edge (left|right|top|bottom), print the events, and exit")
	probeTimeout := flag.Duration("timeout", 30*time.Second, "with --probe-capture: how long to wait for the pointer to reach the edge")
	restoreToken := flag.String("restore-token", "", "with --probe-capture: restore token from a previous run, to skip the consent dialog")
	debug := flag.Bool("debug", false, "enable debug logging")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	if *probe {
		return probeUinput()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Handled before config loading, like --probe-uinput. The signal context
	// matters here: Ctrl+C must still hand the pointer back.
	if *probeCap != "" {
		return probeCapture(ctx, *probeCap, *probeTimeout, *restoreToken)
	}

	if *configPath == "" {
		*configPath = config.DefaultPath()
	}

	var cfg *config.Config
	if !*fake {
		_, statErr := os.Stat(*configPath)
		switch {
		case statErr == nil:
			loaded, err := config.Load(*configPath)
			if err != nil {
				return err
			}
			cfg = loaded
		case errors.Is(statErr, os.ErrNotExist):
			// Survivable: the applet can supply one via SetConfig.
			slog.Warn("no config yet; waiting for SetConfig", "path", *configPath)
		default:
			// Anything else (an unreadable directory, bad permissions) is a
			// real fault and must not masquerade as "not configured yet".
			return fmt.Errorf("stat config %s: %w", *configPath, statErr)
		}
	}

	store := state.NewStore()
	if cfg != nil {
		store.Update(func(s *state.Snapshot) {
			s.Host = cfg.Host
			s.MachineName = cfg.Name
		})
	}

	busConn, err := godbus.SessionBus()
	if err != nil {
		return fmt.Errorf("connect to session bus: %w", err)
	}

	// --fake is documented as "no network, no uinput"; an empty config path
	// extends that to "no writes", so a D-Bus SetConfig from an applet under
	// development cannot overwrite the user's real config.toml.
	appCfgPath := *configPath
	if *fake {
		appCfgPath = ""
	}
	a := newApp(appCfgPath, cfg, store)
	a.fake = *fake
	// Seed Configured through the same function SetConfig, SetSecurityKey and
	// ClearSecurityKey use, so the "host and key" rule has exactly one
	// implementation. It must run before Export, which snapshots the store to
	// build the initial property table.
	a.publishConfigured()
	svc := mwbdbus.New(store, a)
	if err := svc.Export(busConn); err != nil {
		return fmt.Errorf("export D-Bus service (is mwbd already running?): %w", err)
	}
	slog.Info("D-Bus service exported", "name", mwbdbus.ServiceName)

	// Our own "you are driving Windows" notification, in place of the
	// portal's generic one.
	go notify.Watch(ctx, store, notify.Bus{Conn: busConn})

	if *fake {
		runFake(ctx, store)
		return nil
	}

	if cfg != nil {
		if _, err := securityKey(cfg); err != nil {
			slog.Warn("security key unavailable; the handshake will fail until this is resolved", "err", err)
		}
	}

	targetScreen := ""
	if cfg != nil {
		targetScreen = cfg.TargetScreen
	}
	mapper, err := detectMapper(ctx, targetScreen)
	if err != nil {
		return fmt.Errorf("detect displays: %w", err)
	}
	slog.Info("desktop geometry", "mapper", mapper)

	mouse, err := input.CreateVirtualMouse("plasma-mwb-mouse")
	if err != nil {
		return fmt.Errorf("create virtual mouse: %w", err)
	}
	defer func() { _ = mouse.Close() }()

	keyboard, err := input.CreateVirtualKeyboard("plasma-mwb-keyboard")
	if err != nil {
		return fmt.Errorf("create virtual keyboard: %w", err)
	}
	defer func() { _ = keyboard.Close() }()
	slog.Info("virtual input devices created")

	handler := &network.Handler{
		Mouse:     mouse,
		Keyboard:  keyboard,
		LocalName: localName(cfg),
	}
	handler.SetMapper(mapper)
	handler.Cursor.Center()

	// One direction Machine for the daemon's lifetime; the capture runner
	// attaches and detaches sessions to it.
	machine := &network.Machine{}
	handler.SetMachine(machine)

	// Publish input focus. The handler reports direction transitions only, so
	// this is a property change per crossing, not per packet. The D-Bus
	// HasFocus property is derived from Direction. This is the only direction
	// sink: Machine.OnChange stays nil so nothing is published twice.
	handler.OnDirection = func(d network.Direction) {
		a.store.Update(func(s *state.Snapshot) { s.Direction = directionState(d) })
	}

	// Reverse control (control_windows): the runner opens a capture session
	// once a peer is connected and feeds it to the Machine.
	runner := newCaptureRunner(ctx, handler, machine, store, realCaptureDeps(),
		a.captureSettings, a.saveCaptureToken, cfg != nil && cfg.ControlWindows)
	handler.OnMatrix = runner.matrixChanged
	a.setCapture(runner)

	// Keep-awake: keeps a Windows peer from locking while this machine is in
	// use. It idles until enabled, and stops the watchers it started on
	// shutdown (closeOnCancel).
	a.installAwake(newAwakeRunner(ctx, store, realAwakeDeps(), a.awakeSettings()))

	// Watch for monitors appearing or disappearing while a connection is up.
	// connectLoop re-detects before every dial, but heartbeats now keep links
	// alive indefinitely, so a dial may not happen for hours — long enough for
	// the cursor to stay mapped against a layout that no longer exists.
	go watchDisplays(ctx, mapperSinks{handler, runner}, func(c context.Context) (input.Mapper, error) {
		cfg, _, _ := a.snapshot()
		target := ""
		if cfg != nil {
			target = cfg.TargetScreen
		}
		return detectMapper(c, target)
	}, displayPollInterval, mapper)

	connectLoop(ctx, a, handler)
	slog.Info("shutting down")
	return nil
}

// detectMapper samples the current display layout and builds a coordinate
// mapper for it. It is called once at startup and again before every connect
// attempt, because the layout changes underfoot whenever a monitor is powered
// off, unplugged, or brought back.
func detectMapper(ctx context.Context, targetScreen string) (input.Mapper, error) {
	detectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	outs, err := display.DetectContext(detectCtx)
	if err != nil {
		return input.Mapper{}, err
	}
	desktop := display.Union(outs)
	target := desktop
	if targetScreen != "" {
		if r, ok := display.Find(outs, targetScreen); ok {
			target = r
		} else {
			slog.Warn("target_screen not found; using the whole desktop",
				"target_screen", targetScreen)
		}
	}
	// Debug, not Info: watchDisplays calls this on a timer, so logging every
	// sample at Info would write a line every few seconds for the life of the
	// daemon. run() logs the initial layout once, and watchDisplays logs any
	// change, so nothing is lost.
	slog.Debug("desktop geometry", "desktop", desktop, "target", target)
	return input.NewMapper(desktop, target), nil
}

// probeUinput creates and destroys the virtual devices, to check permissions
// in isolation from everything else.
func probeUinput() error {
	mouse, err := input.CreateVirtualMouse("plasma-mwb-probe-mouse")
	if err != nil {
		return fmt.Errorf("create virtual mouse: %w", err)
	}
	_ = mouse.Close()

	keyboard, err := input.CreateVirtualKeyboard("plasma-mwb-probe-keyboard")
	if err != nil {
		return fmt.Errorf("create virtual keyboard: %w", err)
	}
	_ = keyboard.Close()

	fmt.Println("uinput OK: virtual mouse and keyboard created and destroyed")
	return nil
}

// closeMessage describes why the receive loop ended, for LastError.
//
// It is never empty. ReceiveLoop returns nil for the two clean endings — EOF
// and ByeBye — which is what happens every time Windows shuts down or PowerToys
// is quit, and those used to publish Phase=error with LastError="": the tray
// asked for attention with an empty tooltip, and the popup showed "Status:
// Error" above an error label hidden for being blank. The phase stays error
// because the daemon is still retrying; only the explanation was missing.
func closeMessage(err error) string {
	if err != nil {
		return err.Error()
	}
	return "the remote machine closed the connection"
}

// connectLoop keeps the daemon connected while enabled, backing off on failure.
func connectLoop(ctx context.Context, a *app, handler *network.Handler) {
	retry := newDialRetry()

	// shutdown() also latches "closed", so a dial that completes after
	// cancellation is closed on arrival rather than adopted.
	go a.closeOnCancel(ctx)

	for ctx.Err() == nil {
		// Connect() is specified to reset the backoff. It runs on the D-Bus
		// goroutine, so it hands the request over through a flag.
		if a.resetBackoff.CompareAndSwap(true, false) {
			retry.reset()
		}

		cfg, enabled, gen := a.snapshot()
		if !enabled || cfg == nil {
			if !a.waitForKick(ctx) {
				return
			}
			continue
		}

		addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.MessagePort())

		// While the host keeps refusing (Windows is locked), the loop redials
		// every second. Those redials leave the published state as it is, so
		// the widget does not flip between connecting and error each second,
		// and they skip the re-detect: watchDisplays keeps the geometry
		// current meanwhile.
		if retry.quiet(addr) {
			slog.Debug("connecting", "addr", addr)
		} else {
			// Re-sample before dialling so a reconnect always starts from
			// current geometry. watchDisplays covers changes that happen while
			// a connection is already up; this covers the gap after a long
			// outage, before the watcher's next tick.
			if m, err := detectMapper(ctx, cfg.TargetScreen); err != nil {
				// A transient kscreen-doctor failure must not kill the daemon;
				// the previous geometry is still the best guess we have.
				slog.Warn("display re-detect failed; keeping previous geometry", "err", err)
			} else {
				handler.SetMapper(m)
			}

			a.store.Update(func(s *state.Snapshot) {
				s.Phase = state.Connecting
				s.Host = cfg.Host
				// LastError is deliberately NOT cleared here. Against a peer
				// that is switched off the loop cycles error -> connecting ->
				// error forever, and clearing would blank the applet tooltip on
				// every pass. It is cleared on a successful connect instead.
			})
			slog.Info("connecting", "addr", addr)
		}

		key, keyErr := securityKey(cfg)
		if keyErr != nil {
			d := retry.next()
			slog.Error("security key unavailable", "err", keyErr, "retry_in", d)
			a.store.Update(func(s *state.Snapshot) {
				s.Phase = state.Errored
				s.LastError = keyErr.Error()
				s.RemoteName = ""
				s.ConnectedSince = 0
			})
			if !a.sleep(ctx, d) {
				return
			}
			continue
		}

		conn, err := network.Connect(addr, key, localName(cfg), 10*time.Second)
		if err != nil {
			d, quiet := retry.failed(addr, err)
			switch {
			case quiet:
				slog.Debug("connection failed", "err", err, "retry_in", d)
			case isRefused(err):
				slog.Error("connection failed; retrying every second while it refuses",
					"err", err, "hint", "Mouse Without Borders closes its port while Windows is locked")
			default:
				slog.Error("connection failed", "err", err, "retry_in", d)
			}
			a.store.Update(func(s *state.Snapshot) {
				s.Phase = state.Errored
				s.LastError = err.Error()
				s.RemoteName = ""
				s.ConnectedSince = 0
			})
			if !a.sleep(ctx, d) {
				return
			}
			continue
		}

		// The dial can block for the full connect timeout. Disconnect,
		// SetConfig, or shutdown may have landed meanwhile — don't adopt a
		// connection nobody is asking for any more. adopt re-checks all three
		// under the lock those take, so the decision and the hand-off cannot be
		// split by a racing Disconnect.
		if !a.adopt(conn, gen) {
			// adopt closed conn itself. If the cause was shutdown, ctx.Err()
			// ends the loop on the next pass; if it was Disconnect, the loop
			// parks in waitForKick; if SetConfig, it redials the new host.
			continue
		}

		// The peer's machine matrix names this daemon by the name it handshook
		// with, and SetConfig can change that name between connections. Take it
		// from the connection rather than from start-up config: a stale name
		// makes matrix.slotOf miss, and switchesAt then silently falls back to
		// its "any edge switches" heuristic until the daemon is restarted.
		//
		// This is the only writer, it runs on this goroutine, and the only
		// reader (the handler, via ReceiveLoop) runs on this goroutine too, so
		// the assignment needs no lock.
		handler.LocalName = conn.LocalName

		retry.reset()
		a.store.Update(func(s *state.Snapshot) {
			s.Phase = state.Connected
			s.RemoteName = conn.RemoteName
			s.ConnectedSince = time.Now().Unix()
			s.LastError = ""
		})
		slog.Info("connected", "remote", conn.RemoteName)

		// Not before the handshake: without a peer there is nowhere to send
		// captured input, and a consent dialog would be confusing.
		capRunner := a.captureRunner()
		capRunner.connected(capturePeer{
			conn: conn, local: conn.LocalName, remote: conn.RemoteName, remoteID: conn.RemoteMachineID(),
		})
		awRunner := a.awakeRunner()
		awRunner.connected(awakePeer{conn: conn, id: conn.MachineID, name: conn.LocalName})

		loopErr := network.ReceiveLoop(conn, handler)
		// ReceiveLoop has already reset the Machine (OnPeerLost); this
		// drains what the session still had queued and closes it, and
		// returns only once it is gone, so the next connection starts clean.
		capRunner.disconnected()
		// No Awake goes out on the dead connection from here on.
		awRunner.disconnected()
		_ = conn.Close()
		a.setConn(nil) // the daemon may be shutting down; the bool is moot here

		msg := closeMessage(loopErr)
		if loopErr != nil {
			slog.Error("receive loop ended", "err", loopErr)
		} else {
			slog.Info("receive loop ended cleanly", "reason", msg)
		}

		if ctx.Err() != nil {
			return // shutting down: don't publish error state on the way out
		}
		// Read-and-clear before the update: Store.Update holds its mutex
		// across the callback, so the callback must not call back into app
		// state that could block.
		selfClosed := a.takeSelfClosed()
		a.store.Update(func(s *state.Snapshot) {
			// The link is down whatever tore it down, so input is certainly
			// not here any more. Clear this before the guard below: SetConfig
			// takes that early return without having cleared it itself, which
			// would leave the applet showing "input is here" while the daemon
			// is redialling.
			s.Direction = state.DirectionLocal
			if selfClosed || s.Phase == state.Disconnected {
				// Disconnect() or SetConfig() tore the link down. The read
				// error that caused is ours, not the peer's — don't surface
				// "use of closed network connection" as a fault.
				return
			}
			s.Phase = state.Errored
			s.LastError = msg
			s.RemoteName = ""
			s.ConnectedSince = 0
		})

		if !a.sleep(ctx, retry.next()) {
			return
		}
	}
}
