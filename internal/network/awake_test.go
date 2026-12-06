// internal/network/awake_test.go
package network

import (
	"testing"

	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

func TestSendAwakePacket(t *testing.T) {
	s := &recordingSender{}
	if err := SendAwake(s, 42, "fedora"); err != nil {
		t.Fatalf("SendAwake: %v", err)
	}
	if s.count() != 1 {
		t.Fatalf("sent %d packets, want 1", s.count())
	}
	p := s.first()
	if p.Type != protocol.Awake {
		t.Errorf("Type = %v, want Awake", p.Type)
	}
	if p.Src != 42 {
		t.Errorf("Src = %d, want 42", p.Src)
	}
	if p.Des != protocol.IDAll {
		t.Errorf("Des = %d, want IDAll", p.Des)
	}
	if got := p.MachineName(); got != "fedora" {
		t.Errorf("MachineName = %q, want fedora", got)
	}
	if n := len(p.Marshal()); n != protocol.PacketSizeEx {
		t.Errorf("marshalled size = %d, want %d", n, protocol.PacketSizeEx)
	}
}
