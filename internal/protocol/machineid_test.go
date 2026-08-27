// internal/protocol/machineid_test.go
package protocol

import "testing"

// TestMachineIDIsStableAcrossCalls is the property the daemon was missing: the
// peer routes to the ID it last saw, so an ID that changes per connection makes
// the machine unreachable after a reconnect.
func TestMachineIDIsStableAcrossCalls(t *testing.T) {
	a := MachineIDFromName("linux")
	for i := 0; i < 100; i++ {
		if got := MachineIDFromName("linux"); got != a {
			t.Fatalf("call %d returned %d, want the same %d every time", i, got, a)
		}
	}
}

// TestMachineIDIgnoresCaseAndPadding: MWB compares machine names
// case-insensitively and trims them, so the ID must not shift when the name is
// spelled differently.
func TestMachineIDIgnoresCaseAndPadding(t *testing.T) {
	want := MachineIDFromName("linux")
	for _, n := range []string{"Linux", "LINUX", " linux ", "linux\t"} {
		if got := MachineIDFromName(n); got != want {
			t.Errorf("MachineIDFromName(%q) = %d, want %d", n, got, want)
		}
	}
}

// TestMachineIDsDifferBetweenMachines: two machines sharing an ID would have
// the peer route input to the wrong one.
func TestMachineIDsDifferBetweenMachines(t *testing.T) {
	if MachineIDFromName("linux") == MachineIDFromName("WINPC") {
		t.Error("two different machine names collided")
	}
}

// TestMachineIDAvoidsReservedValues: 0 is unset and IDAll is the broadcast
// address, so neither may be handed out as a machine's own ID.
func TestMachineIDAvoidsReservedValues(t *testing.T) {
	names := []string{"linux", "WINPC", "", " ", "a", "desktop-1", "laptop"}
	for _, n := range names {
		id := MachineIDFromName(n)
		if id == 0 || id == IDAll {
			t.Errorf("MachineIDFromName(%q) = %d, which is reserved", n, id)
		}
		if id > 0x7FFFFFFF {
			t.Errorf("MachineIDFromName(%q) = %d, which is negative as a signed int", n, id)
		}
	}
}
