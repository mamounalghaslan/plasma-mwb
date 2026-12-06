package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// localLock is this machine's Plasma automatic screen lock setting.
type localLock struct {
	Autolock bool
	Minutes  int
}

// defaultLocalLock is what Plasma uses when kscreenlockerrc says nothing.
var defaultLocalLock = localLock{Autolock: true, Minutes: 5}

// lockConfigPath is the location of Plasma's screen locker settings.
func lockConfigPath() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "kscreenlockerrc")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "kscreenlockerrc")
}

// readLocalLock reads Autolock and Timeout from the [Daemon] group. A missing
// file or key yields Plasma's defaults; any other read error is returned.
func readLocalLock(path string) (localLock, error) {
	l := defaultLocalLock
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	inDaemon := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inDaemon = line == "[Daemon]"
			continue
		}
		if !inDaemon {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if i := strings.Index(key, "["); i >= 0 {
			key = key[:i] // KConfig suffix such as [$i]
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Autolock":
			switch strings.ToLower(value) {
			case "true", "on", "yes", "1":
				l.Autolock = true
			case "false", "off", "no", "0":
				l.Autolock = false
			}
		case "Timeout":
			if n, err := strconv.Atoi(value); err == nil {
				l.Minutes = n
			}
		}
	}
	return l, nil
}

// published is the LocalLockMinutes value: 0 when Plasma will not auto-lock.
func (l localLock) published() uint32 {
	if !l.Autolock || l.Minutes <= 0 {
		return 0
	}
	return uint32(l.Minutes)
}

// awakeThreshold is the idle time after which the keep-awake loop stops
// holding Windows awake: Plasma's own lock timeout when matchLock is set and
// Plasma auto-locks, otherwise the configured minutes.
func awakeThreshold(minutes int, matchLock bool, l localLock) time.Duration {
	if matchLock && l.published() > 0 {
		return time.Duration(l.Minutes) * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}
