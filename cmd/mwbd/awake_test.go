package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/idle"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

// awakeClock is a fake clock shared by now, newTicker and after. Advance moves
// it and fires every ticker and timer that came due, without blocking, the
// way the real ones do: a ticker whose last tick was not read drops the next.
type awakeClock struct {
	mu      sync.Mutex
	now     time.Time
	tickers []*awakeTicker
	timers  []*awakeTimer
}

type awakeTicker struct {
	period  time.Duration
	next    time.Time
	ch      chan time.Time
	stopped bool
}

type awakeTimer struct {
	at    time.Time
	ch    chan time.Time
	fired bool
}

func newAwakeClock() *awakeClock {
	return &awakeClock{now: time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)}
}

func (c *awakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *awakeClock) NewTicker(d time.Duration) (<-chan time.Time, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tk := &awakeTicker{period: d, next: c.now.Add(d), ch: make(chan time.Time, 1)}
	c.tickers = append(c.tickers, tk)
	return tk.ch, func() {
		c.mu.Lock()
		tk.stopped = true
		c.mu.Unlock()
	}
}

func (c *awakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &awakeTimer{at: c.now.Add(d), ch: make(chan time.Time, 1)}
	c.timers = append(c.timers, tm)
	return tm.ch
}

// Advance moves the clock by d, then fires what came due.
func (c *awakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, tk := range c.tickers {
		if tk.stopped || tk.next.After(c.now) {
			continue
		}
		for !tk.next.After(c.now) {
			tk.next = tk.next.Add(tk.period)
		}
		select {
		case tk.ch <- c.now:
		default:
		}
	}
	for _, tm := range c.timers {
		if tm.fired || tm.at.After(c.now) {
			continue
		}
		tm.fired = true
		tm.ch <- c.now
	}
}

// awakeSender records Awake packets; with err set, every send fails (and is
// still counted as an attempt).
type awakeSender struct {
	mu       sync.Mutex
	sent     []protocol.Packet
	attempts int
	err      error
}

func (s *awakeSender) SendPacket(p *protocol.Packet) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	if s.err != nil {
		return s.err
	}
	s.sent = append(s.sent, *p)
	return nil
}

func (s *awakeSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

func (s *awakeSender) first() protocol.Packet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent[0]
}

func (s *awakeSender) tries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

func (s *awakeSender) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// watchCall is one call of a fake watcher. ret makes the call return an
// error; until then it runs until its context is done.
type watchCall[T any] struct {
	ctx context.Context
	out chan<- T
	ret chan error
}

type awakeHarness struct {
	t      *testing.T
	clock  *awakeClock
	store  *state.Store
	sender *awakeSender
	r      *awakeRunner

	idleCalls chan *watchCall[idle.Event]
	lockCalls chan *watchCall[bool]
	sleeps    chan time.Duration

	mu   sync.Mutex
	lock localLock
	// hold, when set, keeps a cancelled fake watcher from returning until it
	// is closed; cancelled counts the fake watchers that saw cancellation.
	hold      chan struct{}
	cancelled atomic.Int32
}

func newAwakeHarness(t *testing.T, s awakeSettings) *awakeHarness {
	t.Helper()
	h := &awakeHarness{
		t:         t,
		clock:     newAwakeClock(),
		store:     state.NewStore(),
		sender:    &awakeSender{},
		idleCalls: make(chan *watchCall[idle.Event], 16),
		lockCalls: make(chan *watchCall[bool], 16),
		sleeps:    make(chan time.Duration, 16),
		lock:      localLock{Autolock: true, Minutes: 5},
	}
	deps := awakeDeps{
		watchIdle: func(ctx context.Context, out chan<- idle.Event) error {
			return runFakeWatch(h, h.idleCalls, ctx, out)
		},
		watchLock: func(ctx context.Context, out chan<- bool) error {
			return runFakeWatch(h, h.lockCalls, ctx, out)
		},
		readLock: func() (localLock, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.lock, nil
		},
		now:       h.clock.Now,
		newTicker: h.clock.NewTicker,
		after:     h.clock.After,
		sleep: func(ctx context.Context, d time.Duration) bool {
			h.sleeps <- d
			return ctx.Err() == nil
		},
	}
	h.r = newAwakeRunner(context.Background(), h.store, deps, s)
	t.Cleanup(h.r.shutdown)
	return h
}

func runFakeWatch[T any](h *awakeHarness, calls chan *watchCall[T], ctx context.Context, out chan<- T) error {
	c := &watchCall[T]{ctx: ctx, out: out, ret: make(chan error, 1)}
	calls <- c
	select {
	case err := <-c.ret:
		return err
	case <-ctx.Done():
		h.cancelled.Add(1)
		h.mu.Lock()
		hold := h.hold
		h.mu.Unlock()
		if hold != nil {
			<-hold
		}
		return nil
	}
}

func nextCall[T any](t *testing.T, calls chan *watchCall[T]) *watchCall[T] {
	t.Helper()
	select {
	case c := <-calls:
		return c
	case <-time.After(time.Second):
		t.Fatal("watcher not called")
		return nil
	}
}

// handTo hands v to the runner; it returns once the runner has taken it.
func handTo[T any](t *testing.T, c *watchCall[T], v T) {
	t.Helper()
	select {
	case c.out <- v:
	case <-time.After(time.Second):
		t.Fatalf("runner did not take %v", v)
	}
}

func (h *awakeHarness) idleEvent(c *watchCall[idle.Event], k idle.Kind) {
	h.t.Helper()
	handTo(h.t, c, idle.Event{Kind: k, At: h.clock.Now()})
}

// advance moves the fake clock and waits until the runner has handled what
// came due. It settles first: the runner arms its timers relative to the
// clock, so it must be done with earlier events before time moves.
func (h *awakeHarness) advance(d time.Duration) {
	h.t.Helper()
	h.settle()
	h.clock.Advance(d)
	h.settle()
}

// settle returns once the runner has handled everything already delivered.
func (h *awakeHarness) settle() { h.r.do(func() {}) }

// nextSleep returns the next back-off the runner asked for, failing the test
// rather than hanging when there is none.
func (h *awakeHarness) nextSleep() time.Duration {
	h.t.Helper()
	select {
	case d := <-h.sleeps:
		return d
	case <-time.After(time.Second):
		h.t.Fatal("runner did not back off")
		return 0
	}
}

func (h *awakeHarness) snap() state.Snapshot { return h.store.Get() }

func (h *awakeHarness) wantSends(n int) {
	h.t.Helper()
	if got := h.sender.count(); got != n {
		h.t.Fatalf("sent %d Awake packets, want %d", got, n)
	}
}

func (h *awakeHarness) wantKeeping(want bool) {
	h.t.Helper()
	if got := h.snap().KeepingAwake; got != want {
		h.t.Fatalf("KeepingAwake = %v, want %v", got, want)
	}
}

// waitUntil polls cond for up to a second.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	waitFor(t, time.After(time.Second), cond)
}

// eligible brings the runner to sending: connected, unlocked, input proven
// at start+7s with one Awake sent. It returns the two watcher calls.
func (h *awakeHarness) eligible() (*watchCall[idle.Event], *watchCall[bool]) {
	h.t.Helper()
	h.r.connected(awakePeer{conn: h.sender, id: 42, name: "fedora"})
	ic := nextCall(h.t, h.idleCalls)
	lc := nextCall(h.t, h.lockCalls)
	handTo(h.t, lc, false)
	h.idleEvent(ic, idle.Started)
	h.advance(7 * time.Second)
	h.wantSends(1)
	h.wantKeeping(true)
	return ic, lc
}

var oneMinute = awakeSettings{Enabled: true, Minutes: 1}

func TestAwakeSendsWhenActiveAndUnlocked(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	h.eligible() // t0+7s: one send
	p := h.sender.first()
	if p.Type != protocol.Awake || p.Src != 42 || p.MachineName() != "fedora" {
		t.Errorf("sent %+v, want an Awake from 42 named fedora", p)
	}
	h.advance(23 * time.Second) // t0+30s: tick
	h.wantSends(2)
	h.wantKeeping(true)
}

func TestAwakeNoSendBeforeProof(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	h.r.connected(awakePeer{conn: h.sender, id: 42, name: "fedora"})
	ic := nextCall(t, h.idleCalls)
	lc := nextCall(t, h.lockCalls)
	handTo(t, lc, false)
	h.idleEvent(ic, idle.Started)
	h.advance(3 * time.Second)
	h.wantSends(0)
	h.wantKeeping(false)
}

func TestAwakeStopsAfterThreshold(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	ic, _ := h.eligible()       // t0+7s
	h.advance(29 * time.Second) // t0+36s = t; tick at t0+30s sent one
	h.wantSends(2)
	h.idleEvent(ic, idle.Idled) // lastInput = t-5s
	h.advance(54 * time.Second) // t+54s = t0+90s: tick, 59 s idle
	h.wantSends(3)
	h.wantKeeping(true)
	h.advance(2 * time.Second) // t+56s: the threshold passed at t+55s
	h.wantKeeping(false)
	h.advance(28 * time.Second) // t0+120s: tick
	h.wantSends(3)
}

func TestAwakeMatchLockUsesLocalTimeout(t *testing.T) {
	h := newAwakeHarness(t, awakeSettings{Enabled: true, MatchLock: true, Minutes: 1})
	h.mu.Lock()
	h.lock = localLock{Autolock: true, Minutes: 15}
	h.mu.Unlock()
	h.advance(lockPollInterval) // the next poll reads 15 minutes
	ic, _ := h.eligible()
	h.idleEvent(ic, idle.Idled)
	for i := 0; i < 20; i++ { // 10 minutes idle
		h.advance(30 * time.Second)
	}
	h.wantKeeping(true)
	if got := h.sender.count(); got < 20 {
		t.Errorf("sent %d Awake packets in 10 minutes, want at least 20", got)
	}
	if got := h.snap().LocalLockMinutes; got != 15 {
		t.Errorf("LocalLockMinutes = %d, want 15", got)
	}
}

func TestAwakePublishesLocalLockAtStart(t *testing.T) {
	h := newAwakeHarness(t, awakeSettings{Minutes: 1}) // even when off
	h.settle()
	if got := h.snap().LocalLockMinutes; got != 5 {
		t.Errorf("LocalLockMinutes = %d, want 5", got)
	}
	h.mu.Lock()
	h.lock = localLock{Autolock: false, Minutes: 5}
	h.mu.Unlock()
	h.advance(lockPollInterval)
	if got := h.snap().LocalLockMinutes; got != 0 {
		t.Errorf("LocalLockMinutes = %d with autolock off, want 0", got)
	}
}

func TestAwakeStopsWhenLocked(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	ic, lc := h.eligible() // t0+7s
	handTo(t, lc, true)
	h.settle()
	h.wantKeeping(false)
	h.advance(23 * time.Second) // t0+30s: tick
	h.wantSends(1)
	handTo(t, lc, false) // unlocked at u = t0+30s, no new input
	h.advance(2 * time.Second)
	h.idleEvent(ic, idle.Idled) // the probe idles at u+2s
	h.advance(5 * time.Second)  // u+7s
	h.wantSends(1)
	h.wantKeeping(false)
	h.advance(23 * time.Second) // t0+60s: tick
	h.wantSends(1)
}

func TestAwakeStopsAndRetriesWhenWaylandIsLost(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	ic, _ := h.eligible()
	ic.ret <- fmt.Errorf("idle: read: %w", io.EOF)
	waitUntil(t, func() bool { return h.snap().KeepAwakeError != "" })
	snap := h.snap()
	if snap.KeepAwakeError != "lost the connection to the compositor; retrying" {
		t.Errorf("KeepAwakeError = %q", snap.KeepAwakeError)
	}
	if snap.KeepingAwake {
		t.Error("KeepingAwake still true with the compositor gone")
	}
	select {
	case d := <-h.sleeps:
		if d != retryDelay(0) {
			t.Errorf("back-off = %v, want %v", d, retryDelay(0))
		}
	case <-time.After(time.Second):
		t.Fatal("no back-off before the retry")
	}
	ic = nextCall(t, h.idleCalls)
	h.idleEvent(ic, idle.Started)
	h.settle()
	if got := h.snap().KeepAwakeError; got != "" {
		t.Errorf("KeepAwakeError = %q after the watcher started again, want empty", got)
	}
	h.wantKeeping(false) // input must be proven again
	h.advance(7 * time.Second)
	h.wantKeeping(true)
}

func TestAwakeBackOffGrowsAndResets(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	for n := 0; n < 3; n++ {
		ic := nextCall(t, h.idleCalls)
		ic.ret <- errors.New("idle: wl_display error")
		if d := h.nextSleep(); d != retryDelay(n) {
			t.Fatalf("back-off %d = %v, want %v", n, d, retryDelay(n))
		}
	}
	ic := nextCall(t, h.idleCalls)
	h.idleEvent(ic, idle.Started)
	h.settle()
	ic.ret <- fmt.Errorf("idle: read: %w", io.EOF)
	if d := h.nextSleep(); d != retryDelay(0) {
		t.Fatalf("back-off after a start = %v, want %v", d, retryDelay(0))
	}
}

func TestAwakeReportsUnsupported(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	ic := nextCall(t, h.idleCalls)
	ic.ret <- idle.ErrUnsupported
	want := "this desktop does not report idle time (needs ext_idle_notifier_v1 version 2)"
	waitUntil(t, func() bool { return h.snap().KeepAwakeError == want })
}

func TestAwakeReportsNoSession(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	ic := nextCall(t, h.idleCalls)
	ic.ret <- idle.ErrNoSession
	want := "no Wayland session found (WAYLAND_DISPLAY is not set)"
	waitUntil(t, func() bool { return h.snap().KeepAwakeError == want })
}

func TestAwakeReportsLockStateError(t *testing.T) {
	logs := captureDebugSlog(t)
	h := newAwakeHarness(t, oneMinute)
	_, lc := h.eligible()
	lc.ret <- errors.New("dbus: no such service")
	want := "cannot read the screen lock state; retrying"
	waitUntil(t, func() bool { return h.snap().KeepAwakeError == want })
	h.wantKeeping(false)
	h.nextSleep()
	lc = nextCall(t, h.lockCalls)
	handTo(t, lc, false) // unlocked after a gap: proof starts over
	h.settle()
	if got := h.snap().KeepAwakeError; got != "" {
		t.Errorf("KeepAwakeError = %q after the lock watcher recovered, want empty", got)
	}
	h.wantKeeping(false)
	h.advance(7 * time.Second)
	h.wantKeeping(true)
	if n := logCount(logs, "level=INFO", "keep awake: screen lock state lost"); n != 1 {
		t.Errorf("%d lock-state-lost lines, want 1", n)
	}
	if n := logCount(logs, "level=INFO", "keep awake: screen lock state available"); n != 1 {
		t.Errorf("%d lock-state-available lines, want 1", n)
	}
}

func TestAwakeSendFailureIsQuiet(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	h.sender.fail(errors.New("write: broken pipe"))
	h.r.connected(awakePeer{conn: h.sender, id: 42, name: "fedora"})
	ic := nextCall(t, h.idleCalls)
	lc := nextCall(t, h.lockCalls)
	handTo(t, lc, false)
	h.idleEvent(ic, idle.Started)
	h.advance(7 * time.Second)
	if got := h.sender.tries(); got != 1 {
		t.Fatalf("send attempts = %d, want 1", got)
	}
	h.advance(23 * time.Second) // tick: the peer is kept until disconnected
	if got := h.sender.tries(); got != 2 {
		t.Fatalf("send attempts = %d, want 2", got)
	}
	h.r.disconnected()
	h.wantKeeping(false)
	h.advance(30 * time.Second)
	if got := h.sender.tries(); got != 2 {
		t.Fatalf("send attempts = %d after disconnect, want 2", got)
	}
}

func TestAwakeDisableStopsAtOnce(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	ic, lc := h.eligible()
	h.r.setSettings(awakeSettings{Minutes: 1})
	h.wantKeeping(false)
	if got := h.snap().KeepAwakeError; got != "" {
		t.Errorf("KeepAwakeError = %q, want empty", got)
	}
	waitUntil(t, func() bool { return ic.ctx.Err() != nil && lc.ctx.Err() != nil })
	h.advance(23 * time.Second) // t0+30s: tick
	h.wantSends(1)

	// On again: a fresh pair of watchers; an error is cleared by turning off.
	h.r.setSettings(oneMinute)
	ic = nextCall(t, h.idleCalls)
	nextCall(t, h.lockCalls)
	ic.ret <- idle.ErrUnsupported
	waitUntil(t, func() bool { return h.snap().KeepAwakeError != "" })
	h.r.setSettings(awakeSettings{Minutes: 1})
	if got := h.snap().KeepAwakeError; got != "" {
		t.Errorf("KeepAwakeError = %q after turning off, want empty", got)
	}
}

func TestAwakeNoPeerNoSend(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	ic := nextCall(t, h.idleCalls)
	lc := nextCall(t, h.lockCalls)
	handTo(t, lc, false)
	h.idleEvent(ic, idle.Started)
	h.advance(7 * time.Second)
	h.wantSends(0)
	h.wantKeeping(false)
	h.r.connected(awakePeer{conn: h.sender, id: 42, name: "fedora"})
	h.wantSends(1)
	h.wantKeeping(true)
}

func TestAwakeShutdownWaits(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	nextCall(t, h.idleCalls)
	nextCall(t, h.lockCalls)
	hold := make(chan struct{})
	h.mu.Lock()
	h.hold = hold
	h.mu.Unlock()

	done := make(chan struct{})
	go func() {
		h.r.shutdown()
		close(done)
	}()
	waitUntil(t, func() bool { return h.cancelled.Load() == 2 })
	select {
	case <-done:
		t.Fatal("shutdown returned while the watchers were still running")
	case <-time.After(20 * time.Millisecond):
	}
	close(hold)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not return after the watchers exited")
	}
	h.wantKeeping(false)
	h.r.setSettings(oneMinute) // after shutdown: no effect, no hang
	h.r.disconnected()
}

func TestAwakeRunnerNilIsSafe(t *testing.T) {
	var r *awakeRunner
	r.setSettings(oneMinute)
	r.connected(awakePeer{})
	r.disconnected()
	r.shutdown()
}

func TestAwakeNewPeerGetsAwakeAtOnce(t *testing.T) {
	h := newAwakeHarness(t, oneMinute)
	h.eligible()
	next := &awakeSender{}
	h.r.connected(awakePeer{conn: next, id: 42, name: "fedora"})
	if got := next.count(); got != 1 {
		t.Fatalf("new peer got %d Awake packets on connect, want 1", got)
	}
	h.wantSends(1) // nothing more to the old one
}

// captureDebugSlog routes slog, Debug included, to a buffer for one test.
func captureDebugSlog(t *testing.T) *lockedBuffer {
	t.Helper()
	b := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

// logCount counts the log lines containing all of parts.
func logCount(logs *lockedBuffer, parts ...string) int {
	n := 0
	for _, line := range strings.Split(logs.String(), "\n") {
		all := line != ""
		for _, p := range parts {
			all = all && strings.Contains(line, p)
		}
		if all {
			n++
		}
	}
	return n
}

func TestAwakeLogsTransitions(t *testing.T) {
	logs := captureDebugSlog(t)
	h := newAwakeHarness(t, oneMinute)
	ic, _ := h.eligible()
	h.advance(23 * time.Second) // tick
	h.idleEvent(ic, idle.Idled)
	h.idleEvent(ic, idle.Resumed)
	h.settle()

	ic.ret <- fmt.Errorf("idle: read: %w", io.EOF)
	h.nextSleep()
	ic = nextCall(t, h.idleCalls)
	ic.ret <- fmt.Errorf("idle: read: %w", io.EOF) // the retry fails too
	h.nextSleep()
	ic = nextCall(t, h.idleCalls)
	h.idleEvent(ic, idle.Started)
	h.r.setSettings(awakeSettings{Minutes: 1})
	h.settle()

	for _, tc := range []struct {
		parts []string
		want  int
	}{
		{[]string{"level=INFO", "keep awake: on"}, 1},
		{[]string{"level=INFO", "keep awake: off"}, 1},
		{[]string{"level=DEBUG", "keep awake: Awake sent"}, 2},
		{[]string{"level=DEBUG", "keep awake: input", "Idled"}, 1},
		{[]string{"level=DEBUG", "keep awake: input", "Resumed"}, 1},
		{[]string{"level=INFO", "keep awake: idle detection available"}, 2},
		{[]string{"level=INFO", "keep awake: idle detection lost"}, 1},
		{[]string{"level=DEBUG", "keep awake: idle watcher failed"}, 2},
	} {
		if got := logCount(logs, tc.parts...); got != tc.want {
			t.Errorf("%d log lines with %q, want %d\n%s", got, tc.parts, tc.want, logs.String())
		}
	}
}

// When the proof deadline and an Idled event that happened just before it are
// both ready, the event is handled first: the user was not provably active,
// so no Awake goes out. select picks at random, so repeat.
func TestAwakeQueuedIdleEventBeatsTheProofDeadline(t *testing.T) {
	for i := 0; i < 25; i++ {
		h := newAwakeHarness(t, oneMinute)
		h.r.connected(awakePeer{conn: h.sender, id: 42, name: "fedora"})
		ic := nextCall(t, h.idleCalls)
		lc := nextCall(t, h.lockCalls)
		handTo(t, lc, false)
		h.idleEvent(ic, idle.Started)
		h.advance(5 * time.Second)

		// Hold the loop up, as a stalled send would, while the Idled event
		// (stamped now) and the proof deadline (one second on) both fall due.
		entered, release := make(chan struct{}), make(chan struct{})
		go h.r.do(func() {
			close(entered)
			<-release
		})
		<-entered
		idledAt := h.clock.Now()
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			select {
			case ic.out <- idle.Event{Kind: idle.Idled, At: idledAt}:
			case <-time.After(time.Second):
			}
		}()
		time.Sleep(50 * time.Millisecond) // let the send block, event queued
		h.clock.Advance(time.Second)
		close(release)
		<-sent
		h.settle()

		h.wantSends(0)
		h.wantKeeping(false)
		h.r.shutdown()
	}
}
