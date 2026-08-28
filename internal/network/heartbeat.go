// internal/network/heartbeat.go
package network

import (
	"log/slog"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// heartbeatInterval is how often the daemon re-announces itself to the peer.
//
// Measured against PowerToys on 2026-08-27: a connection carrying no outbound
// traffic is closed by the Windows peer after 98.98s, and the machine never
// shows up in its layout at all. MWB uses HeartbeatEx as the machine
// announcement, so this is not merely a keepalive — it is what makes the daemon
// visible as a machine in the first place. 15s leaves room for several dropped
// announcements inside the peer's window.
//
// This is a var rather than a const only so tests can shorten it.
var heartbeatInterval = 15 * time.Second

// packetSender is the part of *Conn that runHeartbeat needs. Narrowing it here
// lets the loop be driven at millisecond intervals in tests without standing up
// an encrypted stream.
type packetSender interface {
	SendPacket(*protocol.Packet) error
}

// runHeartbeat announces this machine to the peer every interval until stop is
// closed or a send fails.
//
// A send error ends the loop quietly: it means the connection is already going
// down, and ReceiveLoop is about to see the same fault and publish it. Logging
// it as an error here would surface every ordinary disconnect twice.
func runHeartbeat(s packetSender, machineID uint32, localName string, interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			hb := &protocol.Packet{
				Type: protocol.HeartbeatEx,
				Src:  machineID,
				Des:  protocol.IDAll,
			}
			hb.SetMachineName(localName)
			if err := s.SendPacket(hb); err != nil {
				slog.Debug("heartbeat send failed; connection is going down", "err", err)
				return
			}
		}
	}
}
