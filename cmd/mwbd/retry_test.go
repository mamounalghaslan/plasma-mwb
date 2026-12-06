package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/network"
)

// refusedDialError returns the error network.Connect gives for a host that is
// up but has nothing listening, which is what PowerToys looks like while
// Windows is locked.
func refusedDialError(t *testing.T) error {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	_, err = network.Connect(addr, "key", "test", time.Second)
	if err == nil {
		t.Fatal("dial to a closed port succeeded")
	}
	return err
}

func TestRefusedDialRetriesEverySecond(t *testing.T) {
	refused := refusedDialError(t)
	r := newDialRetry()
	for i := 0; i < 50; i++ {
		if d, _ := r.failed("host:15101", refused); d != refusedRetryInterval {
			t.Fatalf("attempt %d: delay = %v, want %v", i, d, refusedRetryInterval)
		}
	}
}

func TestRefusalsDoNotGrowTheBackoff(t *testing.T) {
	refused := refusedDialError(t)
	r := newDialRetry()
	for i := 0; i < 50; i++ {
		r.failed("host:15101", refused)
	}
	if d, _ := r.failed("host:15101", errors.New("dial: i/o timeout")); d > time.Second {
		t.Errorf("first non-refused delay after refusals = %v, want <= 1s", d)
	}
}

func TestOtherDialFailuresBackOff(t *testing.T) {
	r := newDialRetry()
	var maxSeen time.Duration
	for i := 0; i < 20; i++ {
		d, _ := r.failed("host:15101", errors.New("dial: no route to host"))
		maxSeen = max(maxSeen, d)
	}
	if maxSeen <= refusedRetryInterval {
		t.Errorf("max delay over 20 failures = %v, want the backoff to grow past %v", maxSeen, refusedRetryInterval)
	}
}

func TestQuietOnlyWhileTheSameHostKeepsRefusing(t *testing.T) {
	refused := refusedDialError(t)
	other := errors.New("dial: no route to host")
	r := newDialRetry()

	if r.quiet("a:1") {
		t.Fatal("quiet before any attempt")
	}
	if _, quiet := r.failed("a:1", refused); quiet {
		t.Error("the first refusal was quiet; it should be reported")
	}
	if !r.quiet("a:1") {
		t.Error("not quiet before redialling a host that refused")
	}
	if _, quiet := r.failed("a:1", refused); !quiet {
		t.Error("a repeated refusal was reported; it should be quiet")
	}
	if r.quiet("b:1") {
		t.Error("quiet for a different host")
	}
	if _, quiet := r.failed("a:1", other); quiet || r.quiet("a:1") {
		t.Error("still quiet after a failure that was not a refusal")
	}

	r.failed("a:1", refused)
	r.reset()
	if r.quiet("a:1") {
		t.Error("still quiet after reset")
	}
}
