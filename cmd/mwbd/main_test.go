// cmd/mwbd/main_test.go
package main

import (
	"errors"
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/config"
)

// TestLocalNameSurvivesANilConfig is the regression test for a start-up panic.
//
// run() treats a missing config.toml as survivable — it logs "no config yet;
// waiting for SetConfig" and carries on so the applet can supply one over
// D-Bus. The handler was then built with `LocalName: cfg.Name` on that same nil
// cfg, so the daemon exported its D-Bus service and died a few milliseconds
// later, and the unit's StartLimitBurst=3 turned that into systemd giving up.
func TestLocalNameSurvivesANilConfig(t *testing.T) {
	name := localName(nil) // must not panic
	if name == "" {
		t.Error("localName(nil) = \"\", want this host's name")
	}
	if want := config.DefaultName(); name != want {
		t.Errorf("localName(nil) = %q, want %q (the same fallback Load uses)", name, want)
	}
}

// TestLocalNameUsesTheConfiguredName: with a config, the configured name wins.
func TestLocalNameUsesTheConfiguredName(t *testing.T) {
	if got := localName(&config.Config{Name: "linux-box"}); got != "linux-box" {
		t.Errorf("localName = %q, want %q", got, "linux-box")
	}
}

// TestCloseMessageIsNeverEmpty guards the applet's error rendering. Phase=error
// with LastError="" gives a tray icon demanding attention with an empty tooltip
// and a popup that says "Status: Error" and nothing else — which is what a
// clean remote close produced, since ReceiveLoop reports both EOF and ByeBye as
// a nil error.
func TestCloseMessageIsNeverEmpty(t *testing.T) {
	if got := closeMessage(nil); got == "" {
		t.Error("closeMessage(nil) = \"\", want a description of the clean close")
	}
	if got := closeMessage(errors.New("connection reset by peer")); got != "connection reset by peer" {
		t.Errorf("closeMessage = %q, want the underlying error text", got)
	}
}
