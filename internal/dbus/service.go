// Package dbus exposes the daemon's state and controls on the session bus.
package dbus

import (
	"fmt"

	godbus "github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

const (
	// ServiceName is the well-known bus name. The org.kde.* namespace belongs
	// to upstream KDE and must not be used here.
	ServiceName = "io.github.mamounalghaslan.PlasmaMwb"
	// ObjectPath is the single exported object.
	ObjectPath = godbus.ObjectPath("/io/github/mamounalghaslan/PlasmaMwb")
	// Interface is the daemon's own interface.
	Interface = "io.github.mamounalghaslan.PlasmaMwb1"
)

// Actions are the operations the applet can trigger.
type Actions interface {
	Connect() error
	Disconnect() error
	SetConfig(host, name string) error
	SetSecurityKey(key string) error
	ClearSecurityKey() error
	SetControlWindows(on bool) error
	SetWindowsScreen(size string) error
	SetKeepAwake(enabled, matchLock bool, minutes uint32) error
}

// PropsFromSnapshot converts a state snapshot into D-Bus property values.
//
// HasFocus is deprecated and derived: it is true exactly while Direction is
// "remote-here", the meaning it always had, so an applet that predates
// Direction keeps working. It goes away in a later release.
func PropsFromSnapshot(snap state.Snapshot) map[string]godbus.Variant {
	direction := snap.Direction
	if direction == "" {
		direction = state.DirectionLocal
	}
	return map[string]godbus.Variant{
		"State":          godbus.MakeVariant(string(snap.Phase)),
		"Host":           godbus.MakeVariant(snap.Host),
		"MachineName":    godbus.MakeVariant(snap.MachineName),
		"RemoteName":     godbus.MakeVariant(snap.RemoteName),
		"Direction":      godbus.MakeVariant(direction),
		"HasFocus":       godbus.MakeVariant(direction == state.DirectionRemoteHere),
		"ControlWindows": godbus.MakeVariant(snap.ControlWindows),
		"WindowsScreen":  godbus.MakeVariant(snap.WindowsScreen),
		"ConnectedSince": godbus.MakeVariant(snap.ConnectedSince),
		"LastError":      godbus.MakeVariant(snap.LastError),
		"Configured":     godbus.MakeVariant(snap.Configured),

		"KeepAwake":          godbus.MakeVariant(snap.KeepAwake),
		"KeepAwakeMatchLock": godbus.MakeVariant(snap.KeepAwakeMatchLock),
		"KeepAwakeMinutes":   godbus.MakeVariant(snap.KeepAwakeMinutes),
		"LocalLockMinutes":   godbus.MakeVariant(snap.LocalLockMinutes),
		"KeepingAwake":       godbus.MakeVariant(snap.KeepingAwake),
		"KeepAwakeError":     godbus.MakeVariant(snap.KeepAwakeError),
	}
}

// Service exports the daemon object on the session bus.
type Service struct {
	store   *state.Store
	actions Actions
	props   *prop.Properties
	// last is the set of values already published on the bus. Export seeds it
	// and the single mirroring goroutine is its only writer afterwards, so it
	// needs no mutex.
	last map[string]any
}

// New returns a Service backed by store.
func New(store *state.Store, actions Actions) *Service {
	return &Service{store: store, actions: actions}
}

// D-Bus method implementations. Names are exported verbatim onto the bus.

// Connect starts connecting to the configured host.
func (s *Service) Connect() *godbus.Error {
	if err := s.actions.Connect(); err != nil {
		return godbus.MakeFailedError(err)
	}
	return nil
}

// Disconnect drops the link and stops retrying.
func (s *Service) Disconnect() *godbus.Error {
	if err := s.actions.Disconnect(); err != nil {
		return godbus.MakeFailedError(err)
	}
	return nil
}

// SetConfig persists the host and machine name, then reconnects.
func (s *Service) SetConfig(host, name string) *godbus.Error {
	if err := s.actions.SetConfig(host, name); err != nil {
		return godbus.MakeFailedError(err)
	}
	return nil
}

// SetSecurityKey stores the MWB security key in KWallet.
//
// Write-only by design: there is no matching getter, so the applet can set a
// key but never read one back. The key crosses this boundary exactly once, on
// its way from the config field to the wallet.
func (s *Service) SetSecurityKey(key string) *godbus.Error {
	if key == "" {
		return godbus.NewError(Interface+".Error.InvalidKey",
			[]any{"security key must not be empty; use ClearSecurityKey to remove it"})
	}
	if err := s.actions.SetSecurityKey(key); err != nil {
		return godbus.MakeFailedError(err)
	}
	return nil
}

// ClearSecurityKey removes the stored key. Removing a key that was never set
// succeeds.
func (s *Service) ClearSecurityKey() *godbus.Error {
	if err := s.actions.ClearSecurityKey(); err != nil {
		return godbus.MakeFailedError(err)
	}
	return nil
}

// SetControlWindows turns reverse control on or off: it persists the choice
// and starts or stops the capture session.
func (s *Service) SetControlWindows(on bool) *godbus.Error {
	if err := s.actions.SetControlWindows(on); err != nil {
		return godbus.MakeFailedError(err)
	}
	return nil
}

// SetWindowsScreen sets the Windows desktop's size, WIDTHxHEIGHT ("" for the
// 16:9 default): it persists it and applies it to the pointer at once.
func (s *Service) SetWindowsScreen(size string) *godbus.Error {
	if err := s.actions.SetWindowsScreen(size); err != nil {
		return godbus.MakeFailedError(err)
	}
	return nil
}

// SetKeepAwake turns the keep-Windows-awake feature on or off, sets whether it
// follows this machine's lock timeout, and sets the nudge interval in minutes
// (1 to 60): it persists the choice and applies it at once.
func (s *Service) SetKeepAwake(enabled, matchLock bool, minutes uint32) *godbus.Error {
	if err := s.actions.SetKeepAwake(enabled, matchLock, minutes); err != nil {
		return godbus.MakeFailedError(err)
	}
	return nil
}

// Export publishes the object, claims the bus name, and mirrors state changes
// onto D-Bus properties until the store subscription is cancelled.
func (s *Service) Export(conn *godbus.Conn) error {
	propSpec := map[string]map[string]*prop.Prop{Interface: {}}
	s.last = make(map[string]any)
	for name, v := range PropsFromSnapshot(s.store.Get()) {
		propSpec[Interface][name] = &prop.Prop{
			Value:    v.Value(),
			Writable: false,
			Emit:     prop.EmitTrue,
		}
		s.last[name] = v.Value()
	}

	props, err := prop.Export(conn, ObjectPath, propSpec)
	if err != nil {
		return err
	}
	s.props = props

	if err := conn.Export(s, ObjectPath, Interface); err != nil {
		return err
	}
	node := &introspect.Node{
		Name: string(ObjectPath),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			prop.IntrospectData,
			{
				Name:       Interface,
				Methods:    introspect.Methods(s),
				Properties: props.Introspection(Interface),
			},
		},
	}
	if err := conn.Export(introspect.NewIntrospectable(node),
		ObjectPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		return err
	}

	reply, err := conn.RequestName(ServiceName, godbus.NameFlagDoNotQueue)
	if err != nil {
		return err
	}
	if reply != godbus.RequestNameReplyPrimaryOwner {
		return fmt.Errorf("dbus: name %s is already owned", ServiceName)
	}

	// SetMust panics on a type mismatch. That is safe here only because the
	// table is seeded from PropsFromSnapshot and updated from the same
	// function, so a property's type never changes between the two.
	ch, cancel := s.store.Subscribe()
	go func() {
		defer cancel()
		// Re-read the store on every wakeup instead of using the delivered
		// snapshot. Store drops sends to a full subscriber channel, so a
		// pushed value can be stale, while Get is always current — a dropped
		// notification then coalesces into the next one instead of leaving
		// the property table permanently behind.
		for range ch {
			for name, v := range PropsFromSnapshot(s.store.Get()) {
				// SetMust emits PropertiesChanged unconditionally, one signal
				// per property, with no change comparison of its own. Without
				// this filter a single transition emits ten signals, nine
				// of them for values that did not move — undoing the store's
				// change filtering one layer down.
				if prev, ok := s.last[name]; ok && prev == v.Value() {
					continue
				}
				s.last[name] = v.Value()
				// SetMust, not Set: Set enforces Writable and would return
				// ErrReadOnly for every property here, silently freezing state.
				s.props.SetMust(Interface, name, v.Value())
			}
		}
	}()
	return nil
}
