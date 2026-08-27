// internal/network/heartbeat_test.go
package network

import (
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// setHeartbeatIntervalForTest shortens the production interval so a wiring test
// does not have to wait 15s, and returns a func that restores it. Tests in this
// package do not call t.Parallel, so mutating the package var is safe.
func setHeartbeatIntervalForTest(d time.Duration) func() {
	old := heartbeatInterval
	heartbeatInterval = d
	return func() { heartbeatInterval = old }
}

// recordingSender stands in for *Conn so the heartbeat loop can be driven at
// millisecond intervals without standing up an encrypted stream.
type recordingSender struct {
	mu   sync.Mutex
	sent []protocol.Packet
	err  error
}

func (r *recordingSender) SendPacket(p *protocol.Packet) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.sent = append(r.sent, *p)
	return nil
}

func (r *recordingSender) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent)
}

func (r *recordingSender) first() protocol.Packet {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sent[0]
}

// waitForCount polls until the sender has recorded at least n packets. The
// deadline is enormous relative to the interval the caller uses, so a slow
// machine cannot make this flaky — only a genuinely stalled loop times out.
func waitForCount(t *testing.T, r *recordingSender, n int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if r.count() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("got %d heartbeats within %v, want at least %d", r.count(), within, n)
}

// TestHeartbeatSendsPeriodically is the core of the Task 11 finding: the daemon
// used to send exactly one HeartbeatEx at connect and then go silent, so the
// PowerToys peer reaped the connection after ~99s and never listed the machine
// in its pool. The loop must keep announcing for as long as the link is up.
func TestHeartbeatSendsPeriodically(t *testing.T) {
	s := &recordingSender{}
	stop := make(chan struct{})
	defer close(stop)

	go runHeartbeat(s, 42, "linux", 2*time.Millisecond, stop)

	waitForCount(t, s, 3, 5*time.Second)

	p := s.first()
	if p.Type != protocol.HeartbeatEx {
		t.Errorf("Type = %v, want HeartbeatEx (%v)", p.Type, protocol.HeartbeatEx)
	}
	if p.Src != 42 {
		t.Errorf("Src = %d, want 42 (the local machine ID)", p.Src)
	}
	if p.Des != protocol.IDAll {
		t.Errorf("Des = %d, want IDAll (%d) — the announcement is a broadcast",
			p.Des, protocol.IDAll)
	}
	if got := p.MachineName(); got != "linux" {
		t.Errorf("MachineName = %q, want %q", got, "linux")
	}
}

// TestHeartbeatStopsWhenStopped asserts the loop is tied to the connection's
// lifetime. A heartbeat goroutine that outlived its connection would leak one
// goroutine per reconnect, and the daemon reconnects on every peer timeout.
func TestHeartbeatStopsWhenStopped(t *testing.T) {
	s := &recordingSender{}
	stop := make(chan struct{})

	done := make(chan struct{})
	go func() {
		runHeartbeat(s, 1, "linux", time.Millisecond, stop)
		close(done)
	}()

	waitForCount(t, s, 1, 5*time.Second)
	close(stop)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runHeartbeat did not return after stop was closed")
	}

	settled := s.count()
	time.Sleep(50 * time.Millisecond)
	if got := s.count(); got != settled {
		t.Errorf("heartbeats kept arriving after stop: %d -> %d", settled, got)
	}
}

// TestHeartbeatStopsOnSendError asserts a failed send ends the loop rather than
// spinning against a dead socket. ReceiveLoop sees the same fault and is the one
// that reports it, so this path stays quiet.
func TestHeartbeatStopsOnSendError(t *testing.T) {
	s := &recordingSender{err: errors.New("use of closed network connection")}
	stop := make(chan struct{})
	defer close(stop)

	done := make(chan struct{})
	go func() {
		runHeartbeat(s, 1, "linux", time.Millisecond, stop)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runHeartbeat did not return after a send error")
	}
}

// TestSendPacketIsSafeForConcurrentUse locks in the race the heartbeat goroutine
// introduces: it now writes to the same encrypted stream as ReceiveLoop's Hi and
// heartbeat replies. Without a lock around the CBC writer, two concurrent sends
// interleave cipher blocks and corrupt the stream for the peer. Run under -race.
func TestSendPacketIsSafeForConcurrentUse(t *testing.T) {
	const key = "TestSecurityKey!!"

	clientRaw, serverRaw := net.Pipe()
	defer func() { _ = clientRaw.Close() }()
	defer func() { _ = serverRaw.Close() }()

	// net.Pipe is unbuffered: without a reader every Write blocks forever.
	go func() { _, _ = io.Copy(io.Discard, serverRaw) }()

	enc, err := protocol.NewEncryptWriter(clientRaw, protocol.DeriveKey(key), protocol.FixedIV())
	if err != nil {
		t.Fatal(err)
	}
	c := &Conn{
		raw:       clientRaw,
		enc:       enc,
		magic:     protocol.Get24BitHash(key),
		MachineID: 9,
		LocalName: "linux",
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				p := &protocol.Packet{
					Type: protocol.HeartbeatEx,
					Src:  c.MachineID,
					Des:  protocol.IDAll,
				}
				p.SetMachineName("linux")
				if err := c.SendPacket(p); err != nil {
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestReceiveLoopSendsPeriodicHeartbeats is the wiring test. The unit tests above
// prove runHeartbeat works; this proves ReceiveLoop actually starts it, which is
// the part that was missing in the live run against PowerToys.
func TestReceiveLoopSendsPeriodicHeartbeats(t *testing.T) {
	restore := setHeartbeatIntervalForTest(2 * time.Millisecond)
	defer restore()

	const key = "TestSecurityKey!!"
	aesKey := protocol.DeriveKey(key)
	iv := protocol.FixedIV()
	magic := protocol.Get24BitHash(key)

	clientRaw, serverRaw := net.Pipe()
	defer func() { _ = serverRaw.Close() }()

	cEnc, err := protocol.NewEncryptWriter(clientRaw, aesKey, iv)
	if err != nil {
		t.Fatal(err)
	}
	cDec, err := protocol.NewDecryptReader(clientRaw, aesKey, iv)
	if err != nil {
		t.Fatal(err)
	}
	conn := &Conn{
		raw:       clientRaw,
		enc:       cEnc,
		dec:       cDec,
		magic:     magic,
		MachineID: 42,
		LocalName: "linux",
	}

	sDec, err := protocol.NewDecryptReader(serverRaw, aesKey, iv)
	if err != nil {
		t.Fatal(err)
	}

	loopDone := make(chan struct{})
	go func() {
		_ = ReceiveLoop(conn, &Handler{})
		close(loopDone)
	}()

	// HeartbeatEx is a big packet, so each announcement is PacketSizeEx on the
	// wire. Three of them proves it is a repeating loop, not the single
	// connect-time heartbeat the daemon already sent before this fix.
	for i := 1; i <= 3; i++ {
		if err := serverRaw.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, protocol.PacketSizeEx)
		if _, err := io.ReadFull(sDec, buf); err != nil {
			t.Fatalf("heartbeat %d never arrived: %v", i, err)
		}
		if err := protocol.ValidatePacket(buf, magic); err != nil {
			t.Fatalf("heartbeat %d failed validation: %v", i, err)
		}
		protocol.ClearStamp(buf)
		pkt, err := protocol.UnmarshalPacket(buf)
		if err != nil {
			t.Fatalf("heartbeat %d unmarshal: %v", i, err)
		}
		if pkt.Type != protocol.HeartbeatEx {
			t.Errorf("packet %d Type = %v, want HeartbeatEx", i, pkt.Type)
		}
		if got := pkt.MachineName(); got != "linux" {
			t.Errorf("packet %d MachineName = %q, want %q", i, got, "linux")
		}
	}

	// Closing the connection must end both the receive loop and its heartbeat.
	_ = clientRaw.Close()
	select {
	case <-loopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ReceiveLoop did not return after the connection closed")
	}
}
