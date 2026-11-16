// cmd/mwbd/probe_capture_test.go
//
// Everything here runs against fakes. Nothing in this file may open the real
// InputCapture portal or connect to a bus: doing so pops a consent dialog on
// the developer's desktop.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/capture"
	"github.com/mamounalghaslan/plasma-mwb/internal/capture/ei"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
)

// fakeSession records every call so tests can assert on order.
type fakeSession struct {
	mu    sync.Mutex
	calls []string

	zones       []capture.Zone
	failed      []uint32
	token       string
	version     uint32
	releaseErr  error
	disableErr  error
	signals     chan capture.Signal
	closeSignal sync.Once

	// poke, when set, is nudged after every recorded call so a test can wait
	// for a call without sleeping.
	poke chan struct{}
}

func newFakeSession(zones ...capture.Zone) *fakeSession {
	return &fakeSession{
		zones:   zones,
		token:   "tok-123",
		version: 2,
		signals: make(chan capture.Signal, 16),
	}
}

func (f *fakeSession) record(format string, a ...any) {
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
	f.mu.Unlock()
	if f.poke != nil {
		select {
		case f.poke <- struct{}{}:
		default:
		}
	}
}

func (f *fakeSession) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeSession) RestoreToken() string { return f.token }
func (f *fakeSession) Version() uint32      { return f.version }
func (f *fakeSession) EISFD(context.Context) (int, error) {
	f.record("EISFD")
	return 7, nil
}
func (f *fakeSession) Zones(context.Context) ([]capture.Zone, uint32, error) {
	f.record("Zones")
	return f.zones, 9, nil
}
func (f *fakeSession) SetBarriers(_ context.Context, set uint32, b ...capture.Barrier) ([]uint32, error) {
	f.record("SetBarriers(set=%d, (%d,%d)-(%d,%d) id=%d)", set, b[0].X1, b[0].Y1, b[0].X2, b[0].Y2, b[0].ID)
	return f.failed, nil
}
func (f *fakeSession) Enable(context.Context) error { f.record("Enable"); return nil }
func (f *fakeSession) Disable(ctx context.Context) error {
	f.record("Disable")
	if err := ctx.Err(); err != nil { // like a real call: a dead context fails it
		return err
	}
	return f.disableErr
}
func (f *fakeSession) Release(ctx context.Context, id uint32, x, y float64) error {
	f.record("Release(%d, %g, %g)", id, x, y)
	if err := ctx.Err(); err != nil {
		return err
	}
	return f.releaseErr
}
func (f *fakeSession) Signals() <-chan capture.Signal { return f.signals }
func (f *fakeSession) Close() error {
	f.record("Close")
	f.closeSignal.Do(func() { close(f.signals) })
	return nil
}

// fakeEI is a scripted ei event source.
type fakeEI struct {
	events chan ei.Event
	mu     sync.Mutex
	closed int
}

func newFakeEI() *fakeEI { return &fakeEI{events: make(chan ei.Event, 64)} }

func (e *fakeEI) deps(s *fakeSession) probeDeps {
	return probeDeps{
		open: func(context.Context, string) (capture.Session, error) { return s, nil },
		dialEI: func(_ context.Context, fd int) (<-chan ei.Event, func() error, error) {
			s.record("dialEI(%d)", fd)
			return e.events, func() error {
				e.mu.Lock()
				defer e.mu.Unlock()
				e.closed++
				s.record("closeEI")
				return nil
			}, nil
		},
	}
}

var hd = capture.Zone{W: 1920, H: 1080}

func probe(t *testing.T, ctx context.Context, edge input.Edge, timeout time.Duration, deps probeDeps) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runProbeCapture(ctx, edge, timeout, "", &out, deps)
	return out.String(), err
}

func indexOf(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func has(calls []string, prefix string) bool { return indexOf(calls, prefix) >= 0 }

func TestProbeArmsBarrierOnRequestedEdge(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	out, err := probe(t, context.Background(), input.EdgeRight, 50*time.Millisecond, e.deps(s))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	calls := s.log()
	set := indexOf(calls, "SetBarriers(set=9, (1920,0)-(1920,1079) id=1)")
	enable := indexOf(calls, "Enable")
	if set < 0 || enable < 0 || set > enable {
		t.Fatalf("want SetBarriers (1920,0)-(1920,1079) then Enable, got %v", calls)
	}
	if !strings.Contains(out, "armed: push the pointer into the right edge") {
		t.Errorf("missing armed line:\n%s", out)
	}
	if !strings.Contains(out, "restore token: tok-123") {
		t.Errorf("restore token not printed:\n%s", out)
	}
}

func TestProbeReleasesOnEscape(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 4, X: 5000, Y: 300}
	e.events <- ei.Event{Kind: ei.Key, Key: 1, Pressed: true}

	out, err := probe(t, context.Background(), input.EdgeRight, 5*time.Second, e.deps(s))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if strings.Contains(out, "timed out") {
		t.Errorf("ended by timeout, not by the Escape key:\n%s", out)
	}
	calls := s.log()
	rel := indexOf(calls, "Release(4, 1918, 300)")
	dis := indexOf(calls, "Disable")
	cls := indexOf(calls, "Close")
	if rel < 0 || !(rel < dis && dis < cls) {
		t.Fatalf("want Release(4, 1918, 300), Disable, Close in order, got %v", calls)
	}
	if !strings.Contains(out, "activated: id=4") || !strings.Contains(out, "y=300") {
		t.Errorf("activation not reported with the clamped position:\n%s", out)
	}
	if strings.Contains(out, "5000") && !strings.Contains(out, "raw") {
		t.Errorf("raw position printed without being labelled raw:\n%s", out)
	}
}

// The ei stream and the portal signals are separate channels, so a key can be
// processed before the Activated that explains it. Escape must still release.
func TestProbeEscapeBeforeActivatedStillReleases(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	e.events <- ei.Event{Kind: ei.Key, Key: 1, Pressed: true}
	// Delay the signal so the key is certainly handled first.
	go func() {
		time.Sleep(50 * time.Millisecond)
		s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 8, X: -10, Y: 99999}
	}()
	out, err := probe(t, context.Background(), input.EdgeLeft, 500*time.Millisecond, e.deps(s))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if strings.Contains(out, "timed out") {
		t.Errorf("ended by timeout, not by the Escape key:\n%s", out)
	}
	// Left edge on (0,0,1920,1080): 2 px inside is x=2; y clamps to 1079.
	if !has(s.log(), "Release(8, 2, 1079)") {
		t.Fatalf("calls = %v", s.log())
	}
}

func TestProbeReleasesOnTimeout(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	out, err := probe(t, context.Background(), input.EdgeRight, 50*time.Millisecond, e.deps(s))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	calls := s.log()
	if has(calls, "Release") {
		t.Errorf("Release called though never activated: %v", calls)
	}
	if !has(calls, "Disable") || !has(calls, "Close") || !has(calls, "closeEI") {
		t.Errorf("want Disable, Close and closeEI, got %v", calls)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "not activated") {
		t.Errorf("output must end with 'not activated':\n%s", out)
	}
}

// A seat that never yields Connected or DeviceAdded must not hang the probe.
func TestProbeTimeoutCoversEIThatNeverSpeaks(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI() // never sends anything
	done := make(chan error, 1)
	go func() {
		_, err := probe(t, context.Background(), input.EdgeTop, 80*time.Millisecond, e.deps(s))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not return")
	}
}

func TestProbeReleasesOnDisabledSignal(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 3, X: 1930, Y: 10}
	s.signals <- capture.Signal{Kind: capture.Disabled}

	out, err := probe(t, context.Background(), input.EdgeRight, 5*time.Second, e.deps(s))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if !has(s.log(), "Release(3, 1918, 10)") {
		t.Errorf("Release not attempted after Disabled: %v", s.log())
	}
}

// The compositor has already ended the capture, so a failing Release is
// expected and must not turn a clean exit into an error.
func TestProbeDisabledToleratesReleaseFailure(t *testing.T) {
	s := newFakeSession(hd)
	s.releaseErr = errors.New("no such activation")
	e := newFakeEI()
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 3, X: 1930, Y: 10}
	s.signals <- capture.Signal{Kind: capture.Disabled}
	out, err := probe(t, context.Background(), input.EdgeRight, 5*time.Second, e.deps(s))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

func TestProbePrintsCoalescedMotion(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 1, X: 1925, Y: 50}
	e.events <- ei.Event{Kind: ei.Motion, DX: 1, DY: 2}
	e.events <- ei.Event{Kind: ei.Motion, DX: 3, DY: -1}
	e.events <- ei.Event{Kind: ei.Motion, DX: 0.5, DY: 0}
	e.events <- ei.Event{Kind: ei.Frame}
	e.events <- ei.Event{Kind: ei.Key, Key: 1, Pressed: true}

	out, err := probe(t, context.Background(), input.EdgeRight, 5*time.Second, e.deps(s))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if n := strings.Count(out, "motion dx="); n != 1 {
		t.Fatalf("want one motion line, got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "motion dx=4.5 dy=1\n") {
		t.Errorf("want the summed motion line 'motion dx=4.5 dy=1':\n%s", out)
	}
}

func TestProbePrintsButtonsKeysAndDevices(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	e.events <- ei.Event{Kind: ei.DeviceAdded, Device: 5, Caps: ei.CapPointer | ei.CapButton}
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 1}
	e.events <- ei.Event{Kind: ei.Button, Button: 272, Pressed: true}
	e.events <- ei.Event{Kind: ei.Key, Key: 30, Pressed: true}
	e.events <- ei.Event{Kind: ei.Modifiers, Depressed: 1}
	e.events <- ei.Event{Kind: ei.Scroll, DX: 0, DY: 15}
	e.events <- ei.Event{Kind: ei.Key, Key: 1, Pressed: true}

	out, err := probe(t, context.Background(), input.EdgeRight, 5*time.Second, e.deps(s))
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	for _, want := range []string{"device added", "pointer", "button 272 pressed", "key 30 pressed", "modifiers", "scroll"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// Ctrl+C must put the pointer back. The parent context is cancelled while the
// capture is active; cleanup still has to run on a fresh context.
func TestProbeCancelWhileActivatedReleasesAndCleansUp(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	ctx, cancel := context.WithCancel(context.Background())
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 6, X: 2000, Y: 540}

	done := make(chan error, 1)
	go func() {
		_, err := probe(t, ctx, input.EdgeRight, time.Minute, e.deps(s))
		done <- err
	}()
	deadline := time.After(3 * time.Second)
	waitFor(t, deadline, func() bool { return len(s.signals) == 0 && has(s.log(), "Enable") })
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("err = %v", err)
		}
	case <-deadline:
		t.Fatal("probe did not return after cancel")
	}
	calls := s.log()
	rel, dis, cls := indexOf(calls, "Release(6, 1918, 540)"), indexOf(calls, "Disable"), indexOf(calls, "Close")
	if rel < 0 || !(rel < dis && dis < cls) {
		t.Fatalf("want Release, Disable, Close in order after cancel, got %v", calls)
	}
}

func waitFor(t *testing.T, deadline <-chan time.Time, cond func() bool) {
	t.Helper()
	for !cond() {
		select {
		case <-deadline:
			t.Fatal("condition not reached")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestProbeFailsLoudlyWhenBarrierRejected(t *testing.T) {
	s := newFakeSession(hd)
	s.failed = []uint32{1}
	e := newFakeEI()
	_, err := probe(t, context.Background(), input.EdgeRight, time.Second, e.deps(s))
	if err == nil || !strings.Contains(err.Error(), "barrier") {
		t.Fatalf("err = %v, want a barrier-rejected error", err)
	}
	calls := s.log()
	if has(calls, "Enable") {
		t.Errorf("Enable called after a rejected barrier: %v", calls)
	}
	if !has(calls, "Close") {
		t.Errorf("session not closed on error: %v", calls)
	}
}

func TestProbeReportsConsentDenied(t *testing.T) {
	deps := probeDeps{
		open: func(context.Context, string) (capture.Session, error) {
			return nil, fmt.Errorf("capture: Start: %w", capture.ErrConsentDenied)
		},
		dialEI: func(context.Context, int) (<-chan ei.Event, func() error, error) {
			t.Fatal("dialEI must not run")
			return nil, nil, nil
		},
	}
	out, err := probe(t, context.Background(), input.EdgeRight, time.Second, deps)
	if !errors.Is(err, capture.ErrConsentDenied) {
		t.Fatalf("err = %v, want it to wrap ErrConsentDenied", err)
	}
	if !strings.Contains(out, "consent denied") {
		t.Errorf("output lacks 'consent denied':\n%s", out)
	}
}

// A failure after arming must still disarm and close, and the first error wins.
func TestProbeCleansUpOnEIDialFailure(t *testing.T) {
	s := newFakeSession(hd)
	boom := errors.New("ei handshake failed")
	deps := probeDeps{
		open: func(context.Context, string) (capture.Session, error) { return s, nil },
		dialEI: func(context.Context, int) (<-chan ei.Event, func() error, error) {
			return nil, nil, boom
		},
	}
	_, err := probe(t, context.Background(), input.EdgeRight, time.Second, deps)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap the dial error", err)
	}
	if !has(s.log(), "Close") {
		t.Errorf("session not closed: %v", s.log())
	}
}

func TestProbeEIDisconnectIsAnErrorAndStillReleases(t *testing.T) {
	s := newFakeSession(hd)
	e := newFakeEI()
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 2, X: 1920, Y: 5}
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		waitFor(t, time.After(3*time.Second), func() bool { return has(s.log(), "Enable") })
		time.Sleep(50 * time.Millisecond)
		e.events <- ei.Event{Kind: ei.Disconnected, Explanation: "gone"}
	}()
	_, err := probe(t, context.Background(), input.EdgeRight, 5*time.Second, e.deps(s))
	<-waitDone
	if err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("err = %v, want the disconnect explanation", err)
	}
	if !has(s.log(), "Release(2, 1918, 5)") {
		t.Errorf("Release missing after ei disconnect: %v", s.log())
	}
}

func TestParseEdge(t *testing.T) {
	for in, want := range map[string]input.Edge{
		"left": input.EdgeLeft, "right": input.EdgeRight, "top": input.EdgeTop, "bottom": input.EdgeBottom,
	} {
		got, err := parseEdge(in)
		if err != nil || got != want {
			t.Errorf("parseEdge(%q) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "none", "middle", "RIGHT"} {
		if _, err := parseEdge(bad); err == nil {
			t.Errorf("parseEdge(%q) succeeded, want an error", bad)
		}
	}
}

func TestReleasePoint(t *testing.T) {
	cases := []struct {
		edge   input.Edge
		b      capture.Barrier
		x, y   float64
		wx, wy float64 // released at
		cx, cy float64 // clamped position
	}{
		{input.EdgeRight, capture.Barrier{X1: 1920, Y1: 0, X2: 1920, Y2: 1079}, 5000, 300, 1918, 300, 1919, 300},
		{input.EdgeLeft, capture.Barrier{X1: -1920, Y1: 0, X2: -1920, Y2: 1079}, -9000, -5, -1918, 0, -1920, 0},
		{input.EdgeTop, capture.Barrier{X1: 0, Y1: 0, X2: 1919, Y2: 0}, 99999, -40, 1919, 2, 1919, 0},
		{input.EdgeBottom, capture.Barrier{X1: 0, Y1: 1080, X2: 1919, Y2: 1080}, 700, 1200, 700, 1078, 700, 1079},
	}
	for _, c := range cases {
		cx, cy, rx, ry := clampToBarrier(c.edge, c.b, c.x, c.y)
		if cx != c.cx || cy != c.cy || rx != c.wx || ry != c.wy {
			t.Errorf("%s: clamp=(%g,%g) release=(%g,%g), want clamp=(%g,%g) release=(%g,%g)",
				c.edge, cx, cy, rx, ry, c.cx, c.cy, c.wx, c.wy)
		}
	}
}
