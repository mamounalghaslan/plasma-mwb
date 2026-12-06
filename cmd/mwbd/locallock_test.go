package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeLockrc(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kscreenlockerrc")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustReadLocalLock(t *testing.T, path string) localLock {
	t.Helper()
	l, err := readLocalLock(path)
	if err != nil {
		t.Fatalf("readLocalLock: %v", err)
	}
	return l
}

func TestReadLocalLockThisMachine(t *testing.T) {
	p := writeLockrc(t, "[Daemon]\nLockGrace=0\nTimeout=15\n\n[Greeter][Wallpaper][org.kde.color][General]\nColor=1,2,3\n")
	if got, want := mustReadLocalLock(t, p), (localLock{true, 15}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestReadLocalLockDefaults(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	if got, want := mustReadLocalLock(t, missing), (localLock{true, 5}); got != want {
		t.Fatalf("missing file: got %+v, want %+v", got, want)
	}
	p := writeLockrc(t, "[Daemon]\n")
	if got, want := mustReadLocalLock(t, p), (localLock{true, 5}); got != want {
		t.Fatalf("empty group: got %+v, want %+v", got, want)
	}
}

func TestReadLocalLockAutolockOff(t *testing.T) {
	for _, v := range []string{"false", "False", "off", "NO", "0"} {
		p := writeLockrc(t, "[Daemon]\nAutolock="+v+"\nTimeout=15\n")
		if l := mustReadLocalLock(t, p); l.published() != 0 {
			t.Errorf("Autolock=%s: published() = %d, want 0", v, l.published())
		}
	}
	for _, v := range []string{"true", "On", "yes", "1"} {
		p := writeLockrc(t, "[Daemon]\nAutolock="+v+"\nTimeout=15\n")
		if l := mustReadLocalLock(t, p); l.published() != 15 {
			t.Errorf("Autolock=%s: published() = %d, want 15", v, l.published())
		}
	}
}

func TestReadLocalLockKeySuffix(t *testing.T) {
	p := writeLockrc(t, "[Daemon]\nAutolock[$i]=false\nTimeout[$i]=20\n")
	if got, want := mustReadLocalLock(t, p), (localLock{false, 20}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestReadLocalLockIgnoresOtherGroups(t *testing.T) {
	p := writeLockrc(t, "[Greeter]\nTimeout=99\nAutolock=false\n[Daemon]\nTimeout=7\n[Other]\nTimeout=88\n")
	if got, want := mustReadLocalLock(t, p), (localLock{true, 7}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestReadLocalLockZeroTimeout(t *testing.T) {
	p := writeLockrc(t, "[Daemon]\nTimeout=0\n")
	if l := mustReadLocalLock(t, p); l.published() != 0 {
		t.Fatalf("published() = %d, want 0", l.published())
	}
}

func TestReadLocalLockReadError(t *testing.T) {
	// A directory exists but cannot be read as a file: not "does not exist".
	if _, err := readLocalLock(t.TempDir()); err == nil {
		t.Fatal("expected error for unreadable path")
	}
}

func TestLockConfigPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/x/cfg")
	if got, want := lockConfigPath(), "/x/cfg/kscreenlockerrc"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/home/u")
	if got, want := lockConfigPath(), "/home/u/.config/kscreenlockerrc"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAwakeThreshold(t *testing.T) {
	if got := awakeThreshold(1, false, localLock{true, 15}); got != time.Minute {
		t.Fatalf("got %v, want 1m", got)
	}
	if got := awakeThreshold(1, true, localLock{true, 15}); got != 15*time.Minute {
		t.Fatalf("got %v, want 15m", got)
	}
}

func TestAwakeThresholdFallsBack(t *testing.T) {
	if got := awakeThreshold(3, true, localLock{false, 15}); got != 3*time.Minute {
		t.Fatalf("autolock off: got %v, want 3m", got)
	}
	if got := awakeThreshold(3, true, localLock{true, 0}); got != 3*time.Minute {
		t.Fatalf("zero timeout: got %v, want 3m", got)
	}
}
