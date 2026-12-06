// internal/network/awake.go
package network

import "github.com/mamounalghaslan/plasma-mwb/internal/protocol"

// PacketSender is the part of *Conn that sends one packet. The keep-awake
// runner holds the connection through it, so tests can record what it sends.
type PacketSender interface {
	SendPacket(*protocol.Packet) error
}

// SendAwake tells the peer that this machine's user is active, which keeps
// the peer from locking. It is addressed and named like the HeartbeatEx
// announcement.
func SendAwake(s PacketSender, machineID uint32, name string) error {
	p := &protocol.Packet{
		Type: protocol.Awake,
		Src:  machineID,
		Des:  protocol.IDAll,
	}
	p.SetMachineName(name)
	return s.SendPacket(p)
}
