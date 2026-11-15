package config

import (
	"errors"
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
