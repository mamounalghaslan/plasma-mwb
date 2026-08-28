package supervisor

import (
	"testing"
	"time"
)

func TestBackoffGrowsAndCaps(t *testing.T) {
	b := NewBackoff()
	// Full jitter means individual delays are not monotonic, so assert on the
	// range every draw must respect and on the ceiling being reachable.
	var maxSeen time.Duration
	for i := 0; i < 20; i++ {
		d := b.Next()
		if d < 0 || d > 30*time.Second {
			t.Fatalf("attempt %d: %v out of range", i, d)
		}
		if i >= 5 && d > maxSeen {
			maxSeen = d
		}
	}
	if maxSeen < 15*time.Second {
		t.Errorf("max of final attempts = %v, want the cap to be reachable", maxSeen)
	}
}

func TestBackoffFirstDelayIsAtMostOneSecond(t *testing.T) {
	b := NewBackoff()
	if d := b.Next(); d > time.Second {
		t.Errorf("first delay = %v, want <= 1s", d)
	}
}

func TestResetReturnsToBase(t *testing.T) {
	b := NewBackoff()
	for i := 0; i < 10; i++ {
		b.Next()
	}
	b.Reset()
	if d := b.Next(); d > time.Second {
		t.Errorf("delay after Reset = %v, want <= 1s", d)
	}
}
