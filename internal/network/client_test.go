// internal/network/client_test.go
package network

import (
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

func TestConnectionHandshake(t *testing.T) {
	securityKey := "TestSecurityKey!!"
	aesKey := protocol.DeriveKey(securityKey)
	iv := protocol.FixedIV()
	magic := protocol.Get24BitHash(securityKey)

	// Start a fake MWB server
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	serverDone := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		defer func() { _ = conn.Close() }()

		// Server: create encrypted streams
		enc, err := protocol.NewEncryptWriter(conn, aesKey, iv)
		if err != nil {
			serverDone <- err
			return
		}
		dec, err := protocol.NewDecryptReader(conn, aesKey, iv)
		if err != nil {
			serverDone <- err
			return
		}

		// Server: send random IV block
		ranData := make([]byte, 16)
		_, _ = rand.Read(ranData)
		if _, err := enc.Write(ranData); err != nil {
			serverDone <- err
			return
		}

		// Server: read random IV block from client
		clientRan := make([]byte, 16)
		if _, err := io.ReadFull(dec, clientRan); err != nil {
			serverDone <- err
			return
		}

		// Server: read handshake packets from client (may receive up to 10)
		// Read at least one handshake packet (64 bytes for big packet)
		pktBuf := make([]byte, protocol.PacketSizeEx)
		if _, err := io.ReadFull(dec, pktBuf); err != nil {
			serverDone <- err
			return
		}

		if err := protocol.ValidatePacket(pktBuf, magic); err != nil {
			serverDone <- err
			return
		}
		protocol.ClearStamp(pktBuf)

		pkt, err := protocol.UnmarshalPacket(pktBuf)
		if err != nil {
			serverDone <- err
			return
		}

		if pkt.Type != protocol.Handshake {
			serverDone <- fmt.Errorf("expected Handshake, got %d", pkt.Type)
			return
		}

		// Drain remaining handshake packets (client sends 10)
		for i := 0; i < 9; i++ {
			drain := make([]byte, protocol.PacketSizeEx)
			_, _ = io.ReadFull(dec, drain)
		}

		// Server: send HandshakeAck with inverted machine fields
		ack := &protocol.Packet{
			Type: protocol.HandshakeAck,
			Src:  0x1234, // MWB's TcpSend stamps its own machine id here
			Des:  pkt.Src,
		}
		ack.Handshake.Machine1 = ^pkt.Handshake.Machine1
		ack.Handshake.Machine2 = ^pkt.Handshake.Machine2
		ack.Handshake.Machine3 = ^pkt.Handshake.Machine3
		ack.Handshake.Machine4 = ^pkt.Handshake.Machine4
		ack.SetMachineName("WINHOST")

		ackBuf := ack.Marshal()
		protocol.StampPacket(ackBuf, magic)
		if _, err := enc.Write(ackBuf); err != nil {
			serverDone <- err
			return
		}

		serverDone <- nil
	}()

	// Client: connect and handshake
	addr := ln.Addr().String()
	conn, err := Connect(addr, securityKey, "linux-test", 5*time.Second)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if conn.RemoteName != "WINHOST" {
		t.Errorf("remote name = %q, want %q", conn.RemoteName, "WINHOST")
	}
	if conn.RemoteMachineID() != 0x1234 {
		t.Errorf("remote machine id = %#x, want 0x1234 (the ack's Src)", conn.RemoteMachineID())
	}

	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("server error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for server")
	}
}

// withSendTimeout shortens the per-packet write deadline for one test. Tests
// in this package do not call t.Parallel, so mutating the var is safe.
func withSendTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := sendTimeout
	sendTimeout = d
	t.Cleanup(func() { sendTimeout = old })
}

// pipeConn returns a Conn over one end of a net.Pipe and the peer's end. A
// net.Pipe has no buffer: a write blocks until the other side reads, which is
// what a peer that stopped reading looks like once the kernel buffer is full.
func pipeConn(t *testing.T) (*Conn, net.Conn) {
	t.Helper()
	ours, theirs := net.Pipe()
	t.Cleanup(func() { _ = ours.Close(); _ = theirs.Close() })
	key := protocol.DeriveKey("TestSecurityKey!!")
	enc, err := protocol.NewEncryptWriter(ours, key, protocol.FixedIV())
	if err != nil {
		t.Fatal(err)
	}
	dec, err := protocol.NewDecryptReader(ours, key, protocol.FixedIV())
	if err != nil {
		t.Fatal(err)
	}
	return &Conn{
		raw: ours, enc: enc, dec: dec,
		magic:     protocol.Get24BitHash("TestSecurityKey!!"),
		MachineID: 4242, LocalName: "linux", RemoteID: 42,
	}, theirs
}

// TestSendPacketTimesOutAndClosesOnAStalledPeer: a peer that stops reading
// must not hold a send (and the handler lock around it) until TCP gives up.
// The send fails within the deadline and closes the socket, so the receive
// loop sees the fault and the reconnect logic takes over.
func TestSendPacketTimesOutAndClosesOnAStalledPeer(t *testing.T) {
	withSendTimeout(t, 50*time.Millisecond)
	c, theirs := pipeConn(t)

	done := make(chan error, 1)
	go func() { done <- c.SendPacket(&protocol.Packet{Type: protocol.Mouse}) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("SendPacket to a peer that never reads succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendPacket is still blocked long after the deadline")
	}

	// Closed: the peer's end sees EOF, and our reader fails at once.
	_ = theirs.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := theirs.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("peer read after the failed send = %v, want EOF (connection closed)", err)
	}
	if _, err := c.RecvPacket(); err == nil {
		t.Error("RecvPacket succeeded on a connection that should be closed")
	}
}

// TestSendPacketKeepsAWorkingConnectionOpen: the deadline is per packet; a
// peer that reads keeps the connection.
func TestSendPacketKeepsAWorkingConnectionOpen(t *testing.T) {
	withSendTimeout(t, 50*time.Millisecond)
	c, theirs := pipeConn(t)
	go func() { _, _ = io.Copy(io.Discard, theirs) }()
	for i := 0; i < 3; i++ {
		if err := c.SendPacket(&protocol.Packet{Type: protocol.Mouse}); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		time.Sleep(60 * time.Millisecond) // past one deadline: each send sets its own
	}
	if err := c.SendPacket(&protocol.Packet{Type: protocol.Mouse}); err != nil {
		t.Fatalf("send after idle: %v", err)
	}
}
