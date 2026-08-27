// internal/protocol/machineid.go
package protocol

import (
	"hash/fnv"
	"strings"
)

// MachineIDFromName derives a stable machine ID from a machine name.
//
// MWB mints its own ID at random exactly once and persists it in settings, so a
// machine keeps the same ID for the life of the install. This daemon generated
// a fresh random ID on every connection, which meant that after any reconnect
// the peer was still addressing the ID it had switched to earlier — one that no
// longer belonged to any socket. Measured on 2026-08-27 after roughly fifteen
// reconnects: the TCP link stayed established and our heartbeats kept going
// out, but nothing came back for 53 seconds, and no mouse packet ever arrived.
//
// Deriving the ID from the name gets MWB's stability without needing to persist
// anything. The value is kept positive because MWB stores IDs in a signed int,
// and away from IDAll because that is the broadcast address.
func MachineIDFromName(name string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(name))))
	id := h.Sum32() & 0x7FFFFFFF
	if id == 0 || id == IDAll {
		id = 1
	}
	return id
}
