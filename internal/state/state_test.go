package state

import (
	"testing"
	"time"
)

func TestUpdateNotifiesSubscribers(t *testing.T) {
	s := NewStore()
	ch, cancel := s.Subscribe()
	defer cancel()

	s.Update(func(snap *Snapshot) {
		snap.Phase = Connected
		snap.RemoteName = "DESKTOP-WIN"
	})

	select {
	case got := <-ch:
		if got.Phase != Connected || got.RemoteName != "DESKTOP-WIN" {
			t.Errorf("snapshot = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("no notification received")
	}
}

func TestNoNotificationWhenNothingChanges(t *testing.T) {
	s := NewStore()
	s.Update(func(snap *Snapshot) { snap.Phase = Connected })
	ch, cancel := s.Subscribe()
	defer cancel()

	s.Update(func(snap *Snapshot) { snap.Phase = Connected })

	select {
	case got := <-ch:
		t.Fatalf("unexpected notification: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestCancelStopsDelivery(t *testing.T) {
	s := NewStore()
	ch, cancel := s.Subscribe()
	cancel()
	s.Update(func(snap *Snapshot) { snap.Phase = Connecting })
	if _, open := <-ch; open {
		t.Fatal("channel must be closed after cancel")
	}
}
