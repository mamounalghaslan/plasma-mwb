// Package notify shows a desktop notification while this machine drives the
// Windows machine, so the person always knows where their input went and how
// to get it back.
//
// It replaces the portal's own "KDE Portal Integration" popup, whose text we
// cannot change: `make install` silences that event (see the Makefile), and
// this package posts ours under the Mouse Without Borders name instead.
package notify

import (
	"context"
	"log/slog"

	godbus "github.com/godbus/dbus/v5"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

const (
	// AppName is the application the notification is filed under.
	AppName = "Mouse Without Borders"
	// Icon matches the tray icon while connected.
	Icon = "input-mouse"
	// EscapeHint is the last line of every notification: the way out if the
	// pointer ever gets stuck on the other machine.
	EscapeHint = "Use Super+Shift+Esc to terminate"
)

// Poster is the slice of org.freedesktop.Notifications the Watcher uses.
type Poster interface {
	// Notify shows a notification, replacing replaces when it is not 0, and
	// returns its id.
	Notify(replaces uint32, summary, body string) (uint32, error)
	// Close removes a notification.
	Close(id uint32) error
}

// Body is the notification text for a snapshot: the same sentence the
// widget's popup shows, then the escape hint.
func Body(snap state.Snapshot) string {
	remote := snap.RemoteName
	if remote == "" {
		remote = "Windows"
	}
	return "You're controlling " + remote + " from this machine\n\n" + EscapeHint
}

// Watch posts a notification each time the store's Direction becomes
// "here-remote" and closes it when it leaves, until ctx is done.
func Watch(ctx context.Context, store *state.Store, p Poster) {
	ch, cancel := store.Subscribe()
	defer cancel()

	var id uint32
	driving := false
	for {
		select {
		case <-ctx.Done():
			if id != 0 {
				_ = p.Close(id)
			}
			return
		case <-ch:
		}
		// Re-read rather than trust the delivered value: the store drops
		// sends to a full channel, and Get is always current.
		snap := store.Get()
		now := snap.Direction == state.DirectionHereRemote
		if now == driving {
			continue
		}
		driving = now
		if now {
			newID, err := p.Notify(id, AppName, Body(snap))
			if err != nil {
				slog.Warn("show notification", "err", err)
				continue
			}
			id = newID
		} else if id != 0 {
			if err := p.Close(id); err != nil {
				slog.Debug("close notification", "err", err)
			}
			id = 0
		}
	}
}

// Bus posts notifications over the session bus.
type Bus struct{ Conn *godbus.Conn }

const (
	busName = "org.freedesktop.Notifications"
	busPath = godbus.ObjectPath("/org/freedesktop/Notifications")
)

// Notify implements Poster.
func (b Bus) Notify(replaces uint32, summary, body string) (uint32, error) {
	// The popup stays up until Watch closes it when the pointer comes back:
	// Plasma keeps a timeout-0 notification on screen. Normal urgency, not
	// critical: critical would also keep it up, but Plasma draws it with a
	// red alarm bar, and crossing to Windows is not an alarm.
	hints := map[string]godbus.Variant{"urgency": godbus.MakeVariant(byte(1))}
	var id uint32
	err := b.Conn.Object(busName, busPath).Call(busName+".Notify", 0,
		AppName, replaces, Icon, summary, body, []string{}, hints, int32(0)).Store(&id)
	return id, err
}

// Close implements Poster.
func (b Bus) Close(id uint32) error {
	return b.Conn.Object(busName, busPath).Call(busName+".CloseNotification", 0, id).Err
}
