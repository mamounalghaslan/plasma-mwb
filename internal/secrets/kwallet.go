// internal/secrets/kwallet.go
//
// Package secrets stores the MWB security key in KWallet.
//
// The key is deliberately not in config.toml: internal/config rejects a file
// that contains one. The daemon owns wallet access so the applet never holds
// the secret beyond the moment it crosses D-Bus.
package secrets

import (
	"errors"
	"fmt"

	"github.com/godbus/dbus/v5"
)

const (
	service = "org.kde.kwalletd6"
	objPath = "/modules/kwalletd6"
	iface   = "org.kde.KWallet"

	// folder, entryKey, and appID are the wallet coordinates of the key. They
	// are part of the on-disk contract: changing one strands every key already
	// stored under the old name.
	folder   = "plasma-mwb"
	entryKey = "security-key"
	appID    = "plasma-mwb"
)

// ErrNoKey means the wallet opened fine but holds no key. That is the state of
// a fresh install, not a fault, so callers can prompt instead of retrying.
var ErrNoKey = errors.New("no security key in the wallet")

// Caller is the part of dbus.BusObject this package uses. Narrowing it here is
// what lets the call sequence be tested without a running kwalletd.
type Caller interface {
	Call(method string, flags dbus.Flags, args ...any) *dbus.Call
}

// Wallet reads and writes the security key.
type Wallet struct {
	obj Caller
}

// New returns a Wallet backed by obj.
func New(obj Caller) *Wallet { return &Wallet{obj: obj} }

// Open connects to the session bus and returns a Wallet for kwalletd6.
func Open() (*Wallet, error) {
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil, fmt.Errorf("session bus: %w", err)
	}
	return New(conn.Object(service, dbus.ObjectPath(objPath))), nil
}

func (w *Wallet) call(method string, out any, args ...any) error {
	c := w.obj.Call(iface+"."+method, 0, args...)
	if c.Err != nil {
		return fmt.Errorf("%s: %w", method, c.Err)
	}
	if out == nil {
		return nil
	}
	if err := c.Store(out); err != nil {
		return fmt.Errorf("%s: decode reply: %w", method, err)
	}
	return nil
}

// openHandle opens the user's local wallet and returns its handle.
//
// wId is 0: the daemon has no window for kwalletd to parent an unlock prompt
// to. If the wallet is locked, open fails and the daemon surfaces that through
// LastError rather than blocking on a prompt nobody can see.
func (w *Wallet) openHandle() (int32, error) {
	var name string
	if err := w.call("localWallet", &name); err != nil {
		return 0, err
	}

	var handle int32
	if err := w.call("open", &handle, name, int64(0), appID); err != nil {
		return 0, err
	}
	if handle < 0 {
		return 0, fmt.Errorf("wallet %q would not open; it may be locked", name)
	}
	return handle, nil
}

func (w *Wallet) closeHandle(handle int32) {
	// Best effort: the caller's result matters more than the close, and a
	// failure here means kwalletd is already gone.
	_ = w.call("close", nil, handle, false, appID)
}

// Read returns the stored key, or ErrNoKey if none is set.
func (w *Wallet) Read() (string, error) {
	handle, err := w.openHandle()
	if err != nil {
		return "", err
	}
	defer w.closeHandle(handle)

	var key string
	if err := w.call("readPassword", &key, handle, folder, entryKey, appID); err != nil {
		return "", err
	}
	if key == "" {
		return "", ErrNoKey
	}
	return key, nil
}

// Write stores key, creating the folder on first use.
func (w *Wallet) Write(key string) error {
	handle, err := w.openHandle()
	if err != nil {
		return err
	}
	defer w.closeHandle(handle)

	var exists bool
	if err := w.call("hasFolder", &exists, handle, folder, appID); err != nil {
		return err
	}
	if !exists {
		var created bool
		if err := w.call("createFolder", &created, handle, folder, appID); err != nil {
			return err
		}
		if !created {
			return fmt.Errorf("could not create wallet folder %q", folder)
		}
	}

	var rc int32
	if err := w.call("writePassword", &rc, handle, folder, entryKey, key, appID); err != nil {
		return err
	}
	if rc != 0 {
		return fmt.Errorf("writePassword returned %d", rc)
	}
	return nil
}

// Clear removes the stored key. Removing a key that was never set succeeds.
func (w *Wallet) Clear() error {
	handle, err := w.openHandle()
	if err != nil {
		return err
	}
	defer w.closeHandle(handle)

	var exists bool
	if err := w.call("hasFolder", &exists, handle, folder, appID); err != nil {
		return err
	}
	if !exists {
		return nil
	}

	var rc int32
	if err := w.call("removeEntry", &rc, handle, folder, entryKey, appID); err != nil {
		return err
	}
	if rc != 0 {
		return fmt.Errorf("removeEntry returned %d", rc)
	}
	return nil
}
