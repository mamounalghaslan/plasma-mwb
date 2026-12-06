// cmd/mwbd/screenlock.go
package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	godbus "github.com/godbus/dbus/v5"
)

const (
	screenSaverName  = "org.freedesktop.ScreenSaver"
	screenSaverPath  = godbus.ObjectPath("/ScreenSaver")
	screenSaverIface = "org.freedesktop.ScreenSaver"
	// screenLockBuffer is the capacity of the channel godbus delivers
	// signals into. Lock changes are rare; this only absorbs a burst.
	screenLockBuffer = 16
	// getActiveTimeout bounds the initial GetActive call. A ScreenSaver
	// service that accepts but never answers would otherwise leave the lock
	// state unknown with no error and no retry.
	getActiveTimeout = 5 * time.Second
)

// watchScreenLock sends whether the screen is locked: the current state
// first, then each change. It runs until ctx is done (nil) or the bus
// connection drops (an error, so the keep-awake runner retries).
//
// It uses a private session-bus connection of its own, closed when it
// returns, so a bus fault here cannot disturb the daemon's exported service.
// Every send gives up once ctx is done.
func watchScreenLock(ctx context.Context, out chan<- bool) error {
	bus, err := godbus.SessionBusPrivate()
	if err != nil {
		return fmt.Errorf("connect to session bus: %w", err)
	}
	// Closing the connection also closes the signal channel and fails a call
	// in flight, which is what ends this function when ctx is done.
	defer bus.Close()
	stop := context.AfterFunc(ctx, func() { _ = bus.Close() })
	defer stop()
	if err := bus.Auth(nil); err != nil {
		return fmt.Errorf("session bus auth: %w", err)
	}
	if err := bus.Hello(); err != nil {
		return fmt.Errorf("session bus hello: %w", err)
	}

	// Subscribe before reading the state, so no change falls in between.
	sigs := make(chan *godbus.Signal, screenLockBuffer)
	bus.Signal(sigs)
	if err := bus.AddMatchSignal(
		godbus.WithMatchObjectPath(screenSaverPath),
		godbus.WithMatchInterface(screenSaverIface),
		godbus.WithMatchMember("ActiveChanged"),
	); err != nil {
		return ctxOr(ctx, fmt.Errorf("subscribe to ActiveChanged: %w", err))
	}

	var active bool
	callCtx, cancel := context.WithTimeout(ctx, getActiveTimeout)
	defer cancel()
	call := bus.Object(screenSaverName, screenSaverPath).
		CallWithContext(callCtx, screenSaverIface+".GetActive", 0)
	if err := call.Store(&active); err != nil {
		return ctxOr(ctx, fmt.Errorf("GetActive: %w", err))
	}
	if !sendLock(ctx, out, active) {
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case sig, ok := <-sigs:
			if !ok {
				return ctxOr(ctx, errors.New("session bus connection closed"))
			}
			if sig.Path != screenSaverPath || sig.Name != screenSaverIface+".ActiveChanged" || len(sig.Body) != 1 {
				continue
			}
			v, ok := sig.Body[0].(bool)
			if !ok {
				continue
			}
			if !sendLock(ctx, out, v) {
				return nil
			}
		}
	}
}

// sendLock hands v to out; false if ctx ended first.
func sendLock(ctx context.Context, out chan<- bool, v bool) bool {
	select {
	case out <- v:
		return true
	case <-ctx.Done():
		return false
	}
}

// ctxOr is nil once ctx is done (the failure was our own close), else err.
func ctxOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}
