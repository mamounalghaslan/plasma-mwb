// internal/network/receiver.go
package network

import (
	"errors"
	"io"
	"log/slog"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// ReceiveLoop reads packets from the connection and dispatches them.
//
// It also owns the outbound heartbeat for the life of the connection. MWB uses
// HeartbeatEx as its machine announcement, so a connection that only ever
// answers the peer's traffic is never listed as a machine and gets reaped for
// idleness. Tying the loop's lifetime to this function means it starts and stops
// exactly with the connection, with no goroutine left over per reconnect.
func ReceiveLoop(conn *Conn, handler *Handler) error {
	stop := make(chan struct{})
	defer close(stop)
	go runHeartbeat(conn, conn.MachineID, conn.LocalName, heartbeatInterval, stop)

	// The handler outlives any single connection, so point it at this one and
	// clear it on the way out. A stale peer would send the switch-back request
	// down a closed socket.
	handler.SetPeer(conn)
	defer handler.SetPeer(nil)

	// A link that drops while this machine holds focus must not leave the
	// indicator stuck on. The handler is reused across reconnects, so this also
	// resets the flag that suppresses a repeat report.
	defer handler.setFocus(false)

	for {
		pkt, err := conn.RecvPacket()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				slog.Info("connection closed by remote")
				return nil
			}
			return err
		}

		switch pkt.Type {
		case protocol.Hi:
			slog.Debug("Hi received, responding with Hello", "localName", conn.LocalName, "machineID", conn.MachineID)
			resp := &protocol.Packet{
				Type: protocol.Hello,
				Src:  conn.MachineID,
				Des:  pkt.Src,
			}
			resp.SetMachineName(conn.LocalName)
			if err := conn.SendPacket(resp); err != nil {
				slog.Error("send Hello response", "err", err)
			}
		case protocol.Heartbeat, protocol.HeartbeatEx, protocol.HeartbeatExL2, protocol.HeartbeatExL3:
			slog.Debug("heartbeat received", "type", pkt.Type, "from", pkt.MachineName())
			resp := &protocol.Packet{
				Type: pkt.Type,
				Src:  conn.MachineID,
				Des:  pkt.Src,
			}
			resp.SetMachineName(conn.LocalName)
			if err := conn.SendPacket(resp); err != nil {
				slog.Error("send heartbeat response", "err", err)
			}
		case protocol.ByeBye:
			slog.Info("remote disconnected (ByeBye)")
			return nil
		case protocol.Invalid:
			slog.Warn("invalid packet received")
		case protocol.Handshake:
			slog.Debug("late handshake packet, ignoring")
		default:
			handler.HandlePacket(pkt)
		}
	}
}
