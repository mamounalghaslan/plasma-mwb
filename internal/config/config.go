// internal/config/config.go
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// ErrKeyInFile reports a security key found in config.toml, which is never
// allowed: the key belongs in KWallet or the environment.
var ErrKeyInFile = errors.New("config.toml contains a `key` field: the security key must come from KWallet or MWB_SECURITY_KEY")

// Config is the on-disk configuration. It never holds the security key.
type Config struct {
	Host         string `toml:"host"`
	Name         string `toml:"name"`
	Port         int    `toml:"port"`
	TargetScreen string `toml:"target_screen"`

	// AutoConnect is nil when the file does not say, which means true. A pointer
	// keeps "unset" distinct from an explicit false, so a Config built in code
	// without this field still connects on start.
	AutoConnect *bool `toml:"autoconnect,omitempty"`

	// ControlWindows arms a screen-edge barrier so this machine's mouse and
	// keyboard drive the peer when the pointer crosses it. Off by default:
	// it needs a one-time permission dialog from the InputCapture portal.
	ControlWindows bool `toml:"control_windows"`
	// CaptureRestoreToken is the portal's token for the approval above,
	// written by the daemon so the dialog is not shown again. It is not a
	// secret: it only lets this user's session skip a dialog it already
	// answered.
	CaptureRestoreToken string `toml:"capture_restore_token,omitempty"`
	// ControlEdge overrides the screen edge that leads to the peer: left,
	// right, top or bottom. Empty derives it from the peer's machine layout.
	ControlEdge string `toml:"control_edge,omitempty"`
}

// controlEdges are the values control_edge accepts, spelled as input.Edge
// prints them. Load does not reject anything else: see the check there.
var controlEdges = []string{"left", "right", "top", "bottom"}

// ConnectOnStart reports whether the daemon should dial the host as soon as it
// starts, rather than waiting for the widget to call Connect.
func (c *Config) ConnectOnStart() bool {
	return c.AutoConnect == nil || *c.AutoConnect
}

// fileConfig mirrors Config plus the forbidden key field, so a stale key is
// reported rather than silently ignored.
type fileConfig struct {
	Host         string `toml:"host"`
	Name         string `toml:"name"`
	Port         int    `toml:"port"`
	TargetScreen string `toml:"target_screen"`
	AutoConnect  *bool  `toml:"autoconnect"`
	Key          string `toml:"key"`

	ControlWindows      bool   `toml:"control_windows"`
	CaptureRestoreToken string `toml:"capture_restore_token"`
	ControlEdge         string `toml:"control_edge"`
}

// maxNameLen is how many bytes MWB puts on the wire for a machine name.
const maxNameLen = 15

// DefaultName returns the machine name to use when the configuration does not
// supply one: this host's name, cut to what fits on the wire.
//
// Load calls it for a config file with no `name`, and the daemon calls it when
// there is no config file at all, so both paths present the same identity to
// the peer instead of two subtly different fallbacks.
func DefaultName() string {
	hostname, _ := os.Hostname()
	if hostname == "" {
		// Anything beats an empty machine name: MWB lists it as a blank row
		// and the machine matrix cannot name a machine it cannot label.
		hostname = "linux"
	}
	return truncateName(hostname)
}

// truncateName cuts name to maxNameLen bytes, dropping a partial rune at the
// end rather than leaving invalid UTF-8 behind.
func truncateName(name string) string {
	if len(name) <= maxNameLen {
		return name
	}
	name = name[:maxNameLen]
	for !utf8.ValidString(name) {
		name = name[:len(name)-1]
	}
	return name
}

// DefaultPath returns ~/.config/plasma-mwb/config.toml.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "plasma-mwb", "config.toml")
}

// Load reads and validates the configuration at path.
func Load(path string) (*Config, error) {
	var fc fileConfig
	if _, err := toml.DecodeFile(path, &fc); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if fc.Key != "" {
		return nil, ErrKeyInFile
	}

	cfg := Config{
		Host:         fc.Host,
		Name:         fc.Name,
		Port:         fc.Port,
		TargetScreen: fc.TargetScreen,
		AutoConnect:  fc.AutoConnect,

		ControlWindows:      fc.ControlWindows,
		CaptureRestoreToken: fc.CaptureRestoreToken,
		ControlEdge:         fc.ControlEdge,
	}
	if cfg.Host == "" {
		return nil, fmt.Errorf("config: host is required")
	}
	if cfg.ControlEdge != "" && !slices.Contains(controlEdges, cfg.ControlEdge) && !cfg.ControlWindows {
		// Unused while reverse control is off, so it must not keep the
		// daemon from starting. With control_windows on, the capture runner
		// reports it as a capture: LastError the widget shows. The value is
		// kept either way, so a Save leaves the user's file as written.
		slog.Warn("config: ignoring control_edge while control_windows is off",
			"control_edge", cfg.ControlEdge, "want", controlEdges)
	}
	if cfg.Port == 0 {
		cfg.Port = 15100
	}
	if cfg.Name == "" {
		cfg.Name = DefaultName()
	}
	cfg.Name = truncateName(cfg.Name)
	return &cfg, nil
}

// Save writes the configuration, creating the directory if needed. It never
// writes the security key: Config has no field for it. The key lives in
// KWallet, or in MWB_SECURITY_KEY for a headless run, and never in a file this
// function could serialize.
func Save(path string, c *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open config: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := toml.NewEncoder(f).Encode(c); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod config: %w", err)
	}
	return nil
}

// SecurityKey returns the MWB security key from the environment.
func (c *Config) SecurityKey() string {
	return os.Getenv("MWB_SECURITY_KEY")
}

// MessagePort is the port MWB uses for the message channel.
//
// Port is a BASE port, not the port the daemon dials. Mouse Without Borders
// uses two adjacent ports — the base for its handshake/discovery channel and
// base+1 for the message channel the daemon actually connects to. With the
// default port = 15100 the daemon dials 15101. Setting port = 15101 makes it
// dial 15102 and loop on connection-refused.
func (c *Config) MessagePort() int {
	return c.Port + 1
}
