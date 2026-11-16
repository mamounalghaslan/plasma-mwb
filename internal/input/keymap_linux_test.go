//go:build linux

// internal/input/keymap_linux_test.go
package input

import "testing"

func TestVKToKeyCode(t *testing.T) {
	tests := []struct {
		name string
		vk   int32
		want uint16
	}{
		{"VK_A", 0x41, KEY_A},
		{"VK_Z", 0x5A, KEY_Z},
		{"VK_0", 0x30, KEY_0},
		{"VK_9", 0x39, KEY_9},
		{"VK_RETURN", 0x0D, KEY_ENTER},
		{"VK_ESCAPE", 0x1B, KEY_ESC},
		{"VK_SPACE", 0x20, KEY_SPACE},
		{"VK_TAB", 0x09, KEY_TAB},
		{"VK_BACK", 0x08, KEY_BACKSPACE},
		{"VK_LSHIFT", 0xA0, KEY_LEFTSHIFT},
		{"VK_RSHIFT", 0xA1, KEY_RIGHTSHIFT},
		{"VK_LCONTROL", 0xA2, KEY_LEFTCTRL},
		{"VK_RCONTROL", 0xA3, KEY_RIGHTCTRL},
		{"VK_LMENU", 0xA4, KEY_LEFTALT},
		{"VK_RMENU", 0xA5, KEY_RIGHTALT},
		{"VK_LWIN", 0x5B, KEY_LEFTMETA},
		{"VK_F1", 0x70, KEY_F1},
		{"VK_F12", 0x7B, KEY_F12},
		{"VK_LEFT", 0x25, KEY_LEFT},
		{"VK_UP", 0x26, KEY_UP},
		{"VK_RIGHT", 0x27, KEY_RIGHT},
		{"VK_DOWN", 0x28, KEY_DOWN},
		{"VK_DELETE", 0x2E, KEY_DELETE},
		{"VK_INSERT", 0x2D, KEY_INSERT},
		{"VK_HOME", 0x24, KEY_HOME},
		{"VK_END", 0x23, KEY_END},
		{"VK_PRIOR", 0x21, KEY_PAGEUP},
		{"VK_NEXT", 0x22, KEY_PAGEDOWN},
		{"unknown", 0xFFF, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := VKToKeyCode(tt.vk)
			if tt.want == 0 {
				if ok {
					t.Errorf("expected unknown for VK 0x%X", tt.vk)
				}
				return
			}
			if !ok || got != tt.want {
				t.Errorf("VKToKeyCode(0x%X) = %d, %v; want %d, true", tt.vk, got, ok, tt.want)
			}
		})
	}
}

// roundTripAliases lists VK codes whose evdev key maps back to a different VK.
// It is empty today because vkMap is one-to-one; an entry here documents a
// deliberate collision rather than letting the test silently weaken.
var roundTripAliases = map[int32]int32{}

func TestKeyCodeToVKRoundTrip(t *testing.T) {
	for vk := range vkMap {
		code, ok := VKToKeyCode(vk)
		if !ok {
			t.Fatalf("VKToKeyCode(0x%X) not ok for a vkMap entry", vk)
		}
		got, _, ok := KeyCodeToVK(code)
		if !ok {
			t.Errorf("KeyCodeToVK(%d) not ok (from VK 0x%X)", code, vk)
			continue
		}
		want := vk
		if alias, has := roundTripAliases[vk]; has {
			want = alias
		}
		if got != want {
			t.Errorf("KeyCodeToVK(VKToKeyCode(0x%X)) = 0x%X, want 0x%X", vk, got, want)
		}
	}
}

// TestForwardMapCoversLettersDigitsAndFunctionKeys guards the ranges the brief
// calls out, so a gap in either direction shows up by name.
func TestForwardMapCoversLettersDigitsAndFunctionKeys(t *testing.T) {
	var ranges = [][2]int32{{0x30, 0x39}, {0x41, 0x5A}, {0x70, 0x87}}
	for _, r := range ranges {
		for vk := r[0]; vk <= r[1]; vk++ {
			code, ok := VKToKeyCode(vk)
			if !ok {
				t.Errorf("VK 0x%X missing from vkMap", vk)
				continue
			}
			if got, _, ok := KeyCodeToVK(code); !ok || got != vk {
				t.Errorf("VK 0x%X does not round trip: got 0x%X, %v", vk, got, ok)
			}
		}
	}
}

func TestExtendedKeys(t *testing.T) {
	tests := []struct {
		name    string
		code    uint16
		wantVK  int32
		wantExt bool
	}{
		{"right ctrl", KEY_RIGHTCTRL, 0xA3, true},
		{"left ctrl", KEY_LEFTCTRL, 0xA2, false},
		{"right alt", KEY_RIGHTALT, 0xA5, true},
		{"left alt", KEY_LEFTALT, 0xA4, false},
		{"numpad enter", KEY_KPENTER, 0x0D, true},
		{"main enter", KEY_ENTER, 0x0D, false},
		{"numpad divide", KEY_KPSLASH, 0x6F, true},
		{"arrow up", KEY_UP, 0x26, true},
		{"delete", KEY_DELETE, 0x2E, true},
		{"left win", KEY_LEFTMETA, 0x5B, true},
		{"print screen", KEY_SYSRQ, 0x2C, true},
		{"pause", KEY_PAUSE, 0x13, true},
		{"letter a", KEY_A, 0x41, false},
		{"numpad 7", KEY_KP7, 0x67, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vk, ext, ok := KeyCodeToVK(tt.code)
			if !ok || vk != tt.wantVK || ext != tt.wantExt {
				t.Errorf("KeyCodeToVK(%d) = (0x%X, %v, %v); want (0x%X, %v, true)",
					tt.code, vk, ext, ok, tt.wantVK, tt.wantExt)
			}
		})
	}
}

// TestEveryExtendedKeyIsMapped makes sure an entry in extendedKeys is never a
// code the inverse map cannot translate, which would make it dead weight.
func TestEveryExtendedKeyIsMapped(t *testing.T) {
	for code := range extendedKeys {
		if _, _, ok := KeyCodeToVK(code); !ok {
			t.Errorf("extendedKeys holds %d but KeyCodeToVK does not know it", code)
		}
	}
}

func TestUnknownKeyCode(t *testing.T) {
	if _, _, ok := KeyCodeToVK(0x2ff); ok {
		t.Error("KeyCodeToVK(0x2ff) ok, want unknown")
	}
}
