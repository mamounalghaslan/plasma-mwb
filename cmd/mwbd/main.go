// cmd/mwbd/main.go
package main

import (
	"context"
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
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
	"github.com/mamounalghaslan/plasma-mwb/internal/supervisor"
)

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

	if *configPath == "" {
		*configPath = config.DefaultPath()
	}

	// A missing config is survivable: the applet can supply one via SetConfig.
	var cfg *config.Config
	if !*fake {
		if _, statErr := os.Stat(*configPath); statErr == nil {
			loaded, err := config.Load(*configPath)
			if err != nil {
				return err
			}
			cfg = loaded
		} else {
			slog.Warn("no config yet; waiting for SetConfig", "path", *configPath)
		}
	}

	store := state.NewStore()
	if cfg != nil {
		store.Update(func(s *state.Snapshot) {
			s.Host = cfg.Host
			s.MachineName = cfg.Name
			s.Configured = cfg.SecurityKey() != ""
		})
	}

	busConn, err := godbus.SessionBus()
	if err != nil {
		return fmt.Errorf("connect to session bus: %w", err)
	}

	a := newApp(*configPath, cfg, store)
	svc := mwbdbus.New(store, a)
	if err := svc.Export(busConn); err != nil {
		return fmt.Errorf("export D-Bus service (is mwbd already running?): %w", err)
	}
	slog.Info("D-Bus service exported", "name", mwbdbus.ServiceName)

	if *fake {
		runFake(ctx, store)
		return nil
	}

	if cfg != nil && cfg.SecurityKey() == "" {
		slog.Warn("MWB_SECURITY_KEY is not set; the handshake will fail until it is")
	}

	outs, err := display.Detect()
	if err != nil {
		return fmt.Errorf("detect displays: %w", err)
	}
	desktop := display.Union(outs)
	target := desktop
	if cfg != nil && cfg.TargetScreen != "" {
		if r, ok := display.Find(outs, cfg.TargetScreen); ok {
			target = r
		} else {
			slog.Warn("target_screen not found; using the whole desktop",
				"target_screen", cfg.TargetScreen)
		}
	}
	slog.Info("desktop geometry", "desktop", desktop, "target", target)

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
		Mouse:    mouse,
		Keyboard: keyboard,
		Mapper:   input.NewMapper(desktop, target),
	}

	connectLoop(ctx, a, handler)
	slog.Info("shutting down")
	return nil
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

// connectLoop keeps the daemon connected while enabled, backing off on failure.
func connectLoop(ctx context.Context, a *app, handler *network.Handler) {
	backoff := supervisor.NewBackoff()

	// Without this, a ReceiveLoop blocked on a read never notices ctx
	// cancellation, and systemctl --user stop hangs until systemd SIGKILLs
	// the process.
	go func() {
		<-ctx.Done()
		a.closeConn()
	}()

	for ctx.Err() == nil {
		cfg, enabled := a.snapshot()
		if !enabled || cfg == nil {
			if !a.waitForKick(ctx) {
				return
			}
			continue
		}

		addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.MessagePort())
		a.store.Update(func(s *state.Snapshot) {
			s.Phase = state.Connecting
			s.Host = cfg.Host
			s.LastError = ""
		})
		slog.Info("connecting", "addr", addr)

		conn, err := network.Connect(addr, cfg.SecurityKey(), cfg.Name, 10*time.Second)
		if err != nil {
			d := backoff.Next()
			slog.Error("connection failed", "err", err, "retry_in", d)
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

		backoff.Reset()
		a.setConn(conn)
		a.store.Update(func(s *state.Snapshot) {
			s.Phase = state.Connected
			s.RemoteName = conn.RemoteName
			s.ConnectedSince = time.Now().Unix()
			s.LastError = ""
		})
		slog.Info("connected", "remote", conn.RemoteName)

		loopErr := network.ReceiveLoop(conn, handler)
		_ = conn.Close()
		a.setConn(nil)

		msg := ""
		if loopErr != nil {
			msg = loopErr.Error()
			slog.Error("receive loop ended", "err", loopErr)
		}

		if ctx.Err() != nil {
			return // shutting down: don't publish error state on the way out
		}
		a.store.Update(func(s *state.Snapshot) {
			if s.Phase == state.Disconnected {
				// Disconnect() already settled the state. The read error it
				// caused is ours, not the peer's — don't surface it.
				return
			}
			s.Phase = state.Errored
			s.LastError = msg
			s.RemoteName = ""
			s.ConnectedSince = 0
			s.HasFocus = false
		})

		if !a.sleep(ctx, backoff.Next()) {
			return
		}
	}
}
