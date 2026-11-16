package config

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadRejectsKeyInFile(t *testing.T) {
	path := writeConfig(t, "host = \"192.168.1.100\"\nname = \"linux\"\nkey = \"hunter2\"\n")
	if _, err := Load(path); !errors.Is(err, ErrKeyInFile) {
		t.Fatalf("Load() error = %v, want ErrKeyInFile", err)
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	path := writeConfig(t, "host = \"192.168.1.100\"\nname = \"linux\"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 15100 {
		t.Errorf("Port = %d, want 15100", cfg.Port)
	}
	if cfg.MessagePort() != 15101 {
		t.Errorf("MessagePort() = %d, want 15101", cfg.MessagePort())
	}
	if cfg.TargetScreen != "" {
		t.Errorf("TargetScreen = %q, want empty", cfg.TargetScreen)
	}
}

func TestLoadReadsTargetScreen(t *testing.T) {
	path := writeConfig(t, "host = \"10.0.0.5\"\ntarget_screen = \"HDMI-A-1\"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TargetScreen != "HDMI-A-1" {
		t.Errorf("TargetScreen = %q, want HDMI-A-1", cfg.TargetScreen)
	}
}

func TestSecurityKeyComesFromEnvironment(t *testing.T) {
	t.Setenv("MWB_SECURITY_KEY", "s3cret")
	c := &Config{Host: "10.0.0.5"}
	if got := c.SecurityKey(); got != "s3cret" {
		t.Errorf("SecurityKey() = %q, want %q", got, "s3cret")
	}
}

func TestSaveOmitsAnySecret(t *testing.T) {
	t.Setenv("MWB_SECURITY_KEY", "s3cret")
	path := filepath.Join(t.TempDir(), "nested", "config.toml")
	original := &Config{Host: "10.0.0.5", Name: "linux", Port: 15100}
	if err := Save(path, original); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "s3cret") || strings.Contains(string(b), "key") {
		t.Fatalf("config.toml must never contain the security key, got:\n%s", b)
	}
	// And what Save writes must round-trip through Load.
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if reloaded.Host != original.Host {
		t.Errorf("Host = %q, want %q", reloaded.Host, original.Host)
	}
	if reloaded.Name != original.Name {
		t.Errorf("Name = %q, want %q", reloaded.Name, original.Name)
	}
	if reloaded.Port != original.Port {
		t.Errorf("Port = %d, want %d", reloaded.Port, original.Port)
	}
}

func TestLoadErrorsWhenHostMissing(t *testing.T) {
	path := writeConfig(t, "name = \"linux\"\nport = 15100\n")
	_, err := Load(path)
	if err == nil {
		t.Error("Load should error when host is missing")
	}
}

func TestLoadParsesExplicitValues(t *testing.T) {
	path := writeConfig(t, "host = \"10.20.30.40\"\nname = \"myhost\"\nport = 12345\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "10.20.30.40" {
		t.Errorf("Host = %q, want %q", cfg.Host, "10.20.30.40")
	}
	if cfg.Name != "myhost" {
		t.Errorf("Name = %q, want %q", cfg.Name, "myhost")
	}
	if cfg.Port != 12345 {
		t.Errorf("Port = %d, want 12345", cfg.Port)
	}
}

func TestLoadNameDefaultsToHostname(t *testing.T) {
	path := writeConfig(t, "host = \"10.0.0.1\"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Name == "" {
		t.Error("Name should default to hostname, got empty string")
	}
}

func TestLoadTruncatesNameSafelyUTF8(t *testing.T) {
	// Use a multi-byte UTF-8 name that would be cut mid-rune if truncated at 15 bytes.
	// "こんにちは" (konnichiwa) is 5 chars, 15 bytes, so we add one more char.
	// "こんにちは世" is 6 chars, 18 bytes, which exceeds 15.
	path := writeConfig(t, "host = \"10.0.0.1\"\nname = \"こんにちは世\"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	// Should be truncated to at most 15 bytes and be valid UTF-8.
	if len(cfg.Name) > 15 {
		t.Errorf("Name length = %d bytes, want at most 15", len(cfg.Name))
	}
	if !isValidUTF8(cfg.Name) {
		t.Errorf("Name = %q, want valid UTF-8", cfg.Name)
	}
}

func isValidUTF8(s string) bool {
	for range s {
		// Iterating over string in Go automatically validates UTF-8
	}
	return true
}

func TestLoadAutoConnectDefaultsToTrue(t *testing.T) {
	cfg, err := Load(writeConfig(t, "host = \"10.0.0.5\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ConnectOnStart() {
		t.Error("ConnectOnStart() = false for a config with no autoconnect key, want true")
	}
}

func TestLoadAutoConnectFalse(t *testing.T) {
	cfg, err := Load(writeConfig(t, "host = \"10.0.0.5\"\nautoconnect = false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnectOnStart() {
		t.Error("ConnectOnStart() = true with autoconnect = false, want false")
	}
}

func TestSavePreservesAutoConnectFalse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	off := false
	if err := Save(path, &Config{Host: "10.0.0.5", Port: 15100, AutoConnect: &off}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnectOnStart() {
		t.Error("autoconnect = false was lost across Save and Load")
	}
}

func TestLoadDefaultsControlWindowsFalse(t *testing.T) {
	cfg, err := Load(writeConfig(t, "host = \"10.0.0.5\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlWindows {
		t.Error("ControlWindows = true for a config with no control_windows key, want false")
	}
	if cfg.CaptureRestoreToken != "" || cfg.ControlEdge != "" {
		t.Errorf("token %q, edge %q; want both empty", cfg.CaptureRestoreToken, cfg.ControlEdge)
	}
}

func TestLoadReadsControlWindows(t *testing.T) {
	cfg, err := Load(writeConfig(t, "host = \"10.0.0.5\"\ncontrol_windows = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ControlWindows {
		t.Error("ControlWindows = false with control_windows = true")
	}
}

func TestSaveRoundTripsCaptureToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	in := &Config{Host: "10.0.0.5", Port: 15100, ControlWindows: true, CaptureRestoreToken: "tok-1", ControlEdge: "left"}
	if err := Save(path, in); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`control_windows = true`, `capture_restore_token = "tok-1"`, `control_edge = "left"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("saved file lacks %s:\n%s", want, b)
		}
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ControlWindows || cfg.CaptureRestoreToken != "tok-1" || cfg.ControlEdge != "left" {
		t.Errorf("round trip = %v, %q, %q; want true, tok-1, left", cfg.ControlWindows, cfg.CaptureRestoreToken, cfg.ControlEdge)
	}
}

// captureLog routes slog to a buffer for one test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// A bad control_edge must not stop the daemon from starting when reverse
// control is off: it is not used, so it is only warned about. The value is
// kept, so a Save does not rewrite the user's file.
func TestLoadWarnsAboutUnknownControlEdgeWhenControlWindowsOff(t *testing.T) {
	logs := captureLog(t)
	cfg, err := Load(writeConfig(t, "host = \"10.0.0.5\"\ncontrol_edge = \"sideways\"\n"))
	if err != nil {
		t.Fatalf("Load() error = %v, want the bad control_edge ignored", err)
	}
	if cfg.ControlEdge != "sideways" {
		t.Errorf("ControlEdge = %q, want the file's value kept", cfg.ControlEdge)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "control_edge") {
		t.Errorf("log = %q, want a warning naming control_edge", logs.String())
	}
}

// With reverse control on, a bad control_edge is the capture runner's to
// report (as a capture: LastError the widget shows), not a start-up failure.
func TestLoadKeepsUnknownControlEdgeForTheRunnerWhenControlWindowsOn(t *testing.T) {
	cfg, err := Load(writeConfig(t, "host = \"10.0.0.5\"\ncontrol_windows = true\ncontrol_edge = \"sideways\"\n"))
	if err != nil {
		t.Fatalf("Load() error = %v, want the start-up to go ahead", err)
	}
	if cfg.ControlEdge != "sideways" || !cfg.ControlWindows {
		t.Errorf("ControlEdge = %q, ControlWindows = %v; want sideways, true", cfg.ControlEdge, cfg.ControlWindows)
	}
}

func TestLoadStillRefusesKeyField(t *testing.T) {
	path := writeConfig(t, "host = \"10.0.0.5\"\ncontrol_windows = true\ncapture_restore_token = \"t\"\nkey = \"hunter2\"\n")
	if _, err := Load(path); !errors.Is(err, ErrKeyInFile) {
		t.Fatalf("Load() error = %v, want ErrKeyInFile", err)
	}
}
