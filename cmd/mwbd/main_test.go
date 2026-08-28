// cmd/mwbd/main_test.go
package main

import (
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
