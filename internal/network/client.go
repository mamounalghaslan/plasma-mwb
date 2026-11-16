// internal/network/client.go
package network

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// sendTimeout bounds one packet write. A packet is a few dozen bytes, so a
// write that cannot finish in this time means the peer has stopped reading
// (it vanished, or the link died without a reset) and the socket buffer is
// full. Without a bound such a write blocks until TCP gives up, about 15
// minutes, while the caller holds the handler's lock: with this machine
// driving the peer, nothing could hand the pointer back meanwhile.
//
// This is a var rather than a const only so tests can shorten it.
var sendTimeout = 2 * time.Second

// Conn represents an established, encrypted MWB connection.
type Conn struct {
	raw        net.Conn
	enc        *protocol.EncryptWriter
	dec        *protocol.DecryptReader
	magic      uint32
	MachineID  uint32
	LocalName  string
	RemoteName string
	// RemoteID is the peer's machine id, taken from the Src of its verified
	// HandshakeAck (MWB's TcpSend stamps its own id there). Packets that
	// drive the peer are addressed to it. 0 if the peer did not say.
	RemoteID uint32

	// sendMu serialises writes to enc. Since the heartbeat runs on its own
	// goroutine it can send at the same moment ReceiveLoop answers a Hi or a
	// heartbeat, and the CBC writer chains state between blocks: two
	// interleaved writes produce a stream the peer cannot decrypt. The ID is
	// assigned under the same lock so wire order matches ID order, which the
	// peer's dedup ring depends on.
	sendMu sync.Mutex
	nextID atomic.Int32
}

// Connect establishes a TCP connection, performs IV exchange and handshake.
func Connect(addr, securityKey, machineName string, timeout time.Duration) (*Conn, error) {
	aesKey := protocol.DeriveKey(securityKey)
	iv := protocol.FixedIV()
	magic := protocol.Get24BitHash(securityKey)

	raw, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	ok := false
	defer func() {
		if !ok {
			_ = raw.Close()
		}
	}()

	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	enc, err := protocol.NewEncryptWriter(raw, aesKey, iv)
	if err != nil {
		return nil, fmt.Errorf("encrypt stream: %w", err)
	}
	dec, err := protocol.NewDecryptReader(raw, aesKey, iv)
	if err != nil {
		return nil, fmt.Errorf("decrypt stream: %w", err)
	}

	// IV exchange: send random 16-byte block, read peer's random block
	ranData := make([]byte, 16)
	if _, err := rand.Read(ranData); err != nil {
		return nil, fmt.Errorf("rand: %w", err)
	}
	if _, err := enc.Write(ranData); err != nil {
		return nil, fmt.Errorf("send IV block: %w", err)
	}
	peerRan := make([]byte, 16)
	if _, err := io.ReadFull(dec, peerRan); err != nil {
		return nil, fmt.Errorf("read IV block: %w", err)
	}

	// The machine ID must be the same on every connection: the peer routes
	// input to the ID it last switched to, so a fresh ID per connection leaves
	// it addressing a machine that no longer exists after any reconnect.
	machineID := protocol.MachineIDFromName(machineName)

	c := &Conn{
		raw:       raw,
		enc:       enc,
		dec:       dec,
		magic:     magic,
		MachineID: machineID,
		LocalName: machineName,
	}

	if err := c.doHandshake(machineName); err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}

	// Send initial heartbeat to trigger device registration on the server
	hb := &protocol.Packet{
		Type: protocol.HeartbeatEx,
		Src:  c.MachineID,
		Des:  protocol.IDAll,
	}
	hb.SetMachineName(machineName)
	if err := c.SendPacket(hb); err != nil {
		return nil, fmt.Errorf("send heartbeat: %w", err)
	}

	ok = true
	return c, nil
}

func (c *Conn) doHandshake(machineName string) error {
	hs := &protocol.Packet{
		Type: protocol.Handshake,
		ID:   1,
		Src:  c.MachineID,
		Des:  0,
	}

	// Random machine fields for challenge
	challenge := make([]byte, 16)
	_, _ = rand.Read(challenge)
	hs.Handshake.Machine1 = uint32(challenge[0])<<24 | uint32(challenge[1])<<16 | uint32(challenge[2])<<8 | uint32(challenge[3])
	hs.Handshake.Machine2 = uint32(challenge[4])<<24 | uint32(challenge[5])<<16 | uint32(challenge[6])<<8 | uint32(challenge[7])
	hs.Handshake.Machine3 = uint32(challenge[8])<<24 | uint32(challenge[9])<<16 | uint32(challenge[10])<<8 | uint32(challenge[11])
	hs.Handshake.Machine4 = uint32(challenge[12])<<24 | uint32(challenge[13])<<16 | uint32(challenge[14])<<8 | uint32(challenge[15])
	hs.SetMachineName(machineName)

	// Expected response: bitwise inverted fields
	expect1 := ^hs.Handshake.Machine1
	expect2 := ^hs.Handshake.Machine2
	expect3 := ^hs.Handshake.Machine3
	expect4 := ^hs.Handshake.Machine4

	// Send 10 handshake packets (per MWB protocol)
	for i := 0; i < 10; i++ {
		if err := c.SendPacket(hs); err != nil {
			return fmt.Errorf("send handshake %d: %w", i, err)
		}
	}

	// Read packets until we get a valid HandshakeAck
	_ = c.raw.SetReadDeadline(time.Now().Add(10 * time.Second))
	defer func() { _ = c.raw.SetReadDeadline(time.Time{}) }()

	for i := 0; i < 20; i++ {
		pkt, err := c.RecvPacket()
		if err != nil {
			return fmt.Errorf("recv: %w", err)
		}

		if pkt.Type == protocol.Handshake {
			// Peer's handshake; respond with ACK
			ack := &protocol.Packet{
				Type: protocol.HandshakeAck,
				Src:  c.MachineID,
				Des:  pkt.Src,
			}
			ack.Handshake.Machine1 = ^pkt.Handshake.Machine1
			ack.Handshake.Machine2 = ^pkt.Handshake.Machine2
			ack.Handshake.Machine3 = ^pkt.Handshake.Machine3
			ack.Handshake.Machine4 = ^pkt.Handshake.Machine4
			ack.SetMachineName(machineName)
			if err := c.SendPacket(ack); err != nil {
				return fmt.Errorf("send handshake ack: %w", err)
			}
			continue
		}

		if pkt.Type == protocol.HandshakeAck {
			if pkt.Handshake.Machine1 == expect1 &&
				pkt.Handshake.Machine2 == expect2 &&
				pkt.Handshake.Machine3 == expect3 &&
				pkt.Handshake.Machine4 == expect4 {
				c.RemoteName = pkt.MachineName()
				if pkt.Src != protocol.IDAll {
					c.RemoteID = pkt.Src
				}
				slog.Info("handshake complete", "remote", c.RemoteName, "remote_id", c.RemoteID)
				return nil
			}
			return fmt.Errorf("handshake verification failed")
		}
	}

	return fmt.Errorf("no HandshakeAck received")
}

// SendPacket marshals, stamps, and sends a packet.
// Automatically assigns an incrementing packet ID (starting at 1) to avoid
// the server's dedup ring buffer which is zero-initialized.
//
// Each write gets sendTimeout. A write that fails, timed out or otherwise,
// closes the connection: a partial write has left the CBC stream out of step
// with the peer anyway, and closing makes ReceiveLoop fail, which runs the
// peer-lost path (the pointer comes home) and hands over to the reconnect
// back-off. Closing the raw socket does not take sendMu, so it cannot
// deadlock with a writer, and any later send fails at once.
func (c *Conn) SendPacket(p *protocol.Packet) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	p.ID = c.nextID.Add(1)
	buf := p.Marshal()
	protocol.StampPacket(buf, c.magic)
	_ = c.raw.SetWriteDeadline(time.Now().Add(sendTimeout))
	if _, err := c.enc.Write(buf); err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			slog.Warn("the peer stopped reading; closing the connection", "timeout", sendTimeout)
		}
		_ = c.raw.Close()
		return err
	}
	return nil
}

// LocalMachineID returns the ID this daemon announced to the peer. The handler
// needs it to stamp the Src of packets it originates, such as the switch-back
// request.
func (c *Conn) LocalMachineID() uint32 { return c.MachineID }

// RemoteMachineID returns the peer's machine id learned in the handshake, or
// 0 if it was not announced.
func (c *Conn) RemoteMachineID() uint32 { return c.RemoteID }

// RecvPacket reads, validates, and unmarshals a packet.
func (c *Conn) RecvPacket() (*protocol.Packet, error) {
	buf := make([]byte, protocol.PacketSize)
	if _, err := io.ReadFull(c.dec, buf); err != nil {
		return nil, fmt.Errorf("read packet: %w", err)
	}

	if err := protocol.ValidatePacket(buf, c.magic); err != nil {
		return nil, err
	}
	protocol.ClearStamp(buf)

	pt := protocol.PackageType(buf[0])
	if protocol.IsBigPacket(pt) {
		ext := make([]byte, protocol.PacketSize)
		if _, err := io.ReadFull(c.dec, ext); err != nil {
			return nil, fmt.Errorf("read extended: %w", err)
		}
		full := make([]byte, protocol.PacketSizeEx)
		copy(full, buf)
		copy(full[protocol.PacketSize:], ext)
		return protocol.UnmarshalPacket(full)
	}

	return protocol.UnmarshalPacket(buf)
}

// Close closes the connection.
func (c *Conn) Close() error {
	return c.raw.Close()
}
