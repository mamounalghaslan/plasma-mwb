// internal/config/config.go
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	// WindowsScreen is the size of the Windows machine's whole desktop, as
	// WIDTHxHEIGHT: with two monitors side by side, their widths added and
	// the taller height. The protocol never says it, and it sets how fast
	// the pointer moves across Windows relative to down (see PeerAspect).
	// Empty assumes 16:9.
	WindowsScreen string `toml:"windows_screen,omitempty"`

	// KeepWindowsAwake sends the peer a periodic Awake packet while this
	// machine is in use, so Windows does not lock under an active user. Off
	// by default.
	KeepWindowsAwake bool `toml:"keep_windows_awake"`
	// KeepAwakeMinutes is how long this machine may be idle before keep-awake
	// stops sending, from MinKeepAwakeMinutes to MaxKeepAwakeMinutes. Load
	// fills in DefaultKeepAwakeMinutes when unset.
	KeepAwakeMinutes int `toml:"keep_awake_minutes,omitempty"`
	// KeepAwakeMatchLock uses Plasma's own screen lock timeout as the idle
	// threshold instead of KeepAwakeMinutes (which applies when automatic
	// lock is off).
	KeepAwakeMatchLock bool `toml:"keep_awake_match_lock"`
}

// Bounds and default for keep_awake_minutes.
const (
	MinKeepAwakeMinutes     = 1
	MaxKeepAwakeMinutes     = 60
	DefaultKeepAwakeMinutes = 1
)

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
	WindowsScreen       string `toml:"windows_screen"`

	KeepWindowsAwake   bool `toml:"keep_windows_awake"`
	KeepAwakeMinutes   int  `toml:"keep_awake_minutes"`
	KeepAwakeMatchLock bool `toml:"keep_awake_match_lock"`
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
		WindowsScreen:       fc.WindowsScreen,

		KeepWindowsAwake:   fc.KeepWindowsAwake,
		KeepAwakeMinutes:   fc.KeepAwakeMinutes,
		KeepAwakeMatchLock: fc.KeepAwakeMatchLock,
	}
	if cfg.KeepAwakeMinutes == 0 {
		// Absent and 0 read the same: the default, with nothing to warn about.
		cfg.KeepAwakeMinutes = DefaultKeepAwakeMinutes
	} else if clamped := min(max(cfg.KeepAwakeMinutes, MinKeepAwakeMinutes), MaxKeepAwakeMinutes); clamped != cfg.KeepAwakeMinutes {
		slog.Warn("config: keep_awake_minutes out of range; clamped",
			"value", cfg.KeepAwakeMinutes, "using", clamped)
		cfg.KeepAwakeMinutes = clamped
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
	if cfg.WindowsScreen != "" {
		if _, _, err := ParseScreenSize(cfg.WindowsScreen); err != nil {
			// Kept, so a Save leaves the user's file as written; motion
			// keeps the 16:9 default meanwhile.
			slog.Warn("config: ignoring windows_screen; assuming 16:9",
				"windows_screen", cfg.WindowsScreen, "err", err)
		}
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

// maxScreenSide bounds each side of a screen size. Windows caps its virtual
// desktop well below it; anything larger is a typo.
const maxScreenSide = 32767

// ParseScreenSize reads WIDTHxHEIGHT. Spaces, an upper-case X and the
// multiplication sign × are accepted, since people type sizes all three ways.
func ParseScreenSize(s string) (w, h int, err error) {
	t := strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	t = strings.NewReplacer("X", "x", "×", "x").Replace(t)
	ws, hs, ok := strings.Cut(t, "x")
	if !ok {
		return 0, 0, fmt.Errorf("screen size %q: want WIDTHxHEIGHT, like 2560x1440", s)
	}
	w, errW := strconv.Atoi(ws)
	h, errH := strconv.Atoi(hs)
	if errW != nil || errH != nil || w <= 0 || h <= 0 || w > maxScreenSide || h > maxScreenSide {
		return 0, 0, fmt.Errorf("screen size %q: want two whole numbers from 1 to %d, like 2560x1440", s, maxScreenSide)
	}
	return w, h, nil
}

// PeerAspect is the Windows desktop's width over its height, from
// WindowsScreen, or 0 when that is unset or unreadable: the Controller then
// assumes 16:9.
func (c *Config) PeerAspect() float64 {
	if c == nil || c.WindowsScreen == "" {
		return 0
	}
	w, h, err := ParseScreenSize(c.WindowsScreen)
	if err != nil {
		return 0
	}
	return float64(w) / float64(h)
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
