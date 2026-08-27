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
	if err := Save(path, &Config{Host: "10.0.0.5", Name: "linux", Port: 15100}); err != nil {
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
	if _, err := Load(path); err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
}
