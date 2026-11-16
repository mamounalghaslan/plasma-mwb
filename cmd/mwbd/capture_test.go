// cmd/mwbd/capture_test.go
//
// Everything here runs against fakes: the capture session, the ei event
// stream, the session opener, the peer connection and the clock. Nothing in
// this file may open the real InputCapture portal or connect to a bus: doing
// so pops a consent dialog on the developer's desktop. Config files live in
// t.TempDir().
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/capture"
	"github.com/mamounalghaslan/plasma-mwb/internal/capture/ei"
	"github.com/mamounalghaslan/plasma-mwb/internal/config"
	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/network"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

const (
	testLocalID  uint32 = 4242
	testRemoteID uint32 = 0x55
)

// fakePeer records the packets sent to the peer. It is also a closable
// connection, as app sees one, and remembers the order of sends and Close.
type fakePeer struct {
	mu     sync.Mutex
	sent   []protocol.Packet
	trace  []string // packet types and "close", in order
	closed bool
	fail   bool // every send fails, as on a link that is already dead
	poke   func()
	// mirror, when set, also gets each packet type, so a test can see sends
	// in one log with the capture session's calls.
	mirror func(string)
}

func (p *fakePeer) SendPacket(pkt *protocol.Packet) error {
	p.mu.Lock()
	p.sent = append(p.sent, *pkt)
	p.trace = append(p.trace, typeName(pkt.Type))
	closed, fail, mirror := p.closed, p.fail, p.mirror
	p.mu.Unlock()
	if mirror != nil {
		mirror(typeName(pkt.Type))
	}
	if p.poke != nil {
		p.poke()
	}
	if closed || fail {
		return errors.New("use of closed network connection")
	}
	return nil
}

func (p *fakePeer) setFail(on bool) {
	p.mu.Lock()
	p.fail = on
	p.mu.Unlock()
}
func (p *fakePeer) LocalMachineID() uint32 { return testLocalID }
func (p *fakePeer) Close() error {
	p.mu.Lock()
	p.closed = true
	p.trace = append(p.trace, "close")
	p.mu.Unlock()
	if p.poke != nil {
		p.poke()
	}
	return nil
}
func (p *fakePeer) order() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.trace...)
}

func (p *fakePeer) packets() []protocol.Packet {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]protocol.Packet(nil), p.sent...)
}

// fakeTimers stands in for time.After. Each request gets its own unbuffered
// channel, which the test fires by hand: fire returns once the runner has
// taken the tick, so a timer the runner abandoned is visible as a fire that
// never completes (fireAsync).
type fakeTimers struct {
	mu   sync.Mutex
	reqs []chan time.Time
	durs []time.Duration
	poke func()
}

func (f *fakeTimers) after(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time)
	f.mu.Lock()
	f.reqs = append(f.reqs, ch)
	f.durs = append(f.durs, d)
	f.mu.Unlock()
	if f.poke != nil {
		f.poke()
	}
	return ch
}

func (f *fakeTimers) durations() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.durs...)
}

func (f *fakeTimers) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *fakeTimers) fire(i int) { <-f.fireAsync(i) }

// fireAsync offers the tick from a goroutine; the returned channel closes
// once the runner has taken it.
func (f *fakeTimers) fireAsync(i int) <-chan struct{} {
	f.mu.Lock()
	ch := f.reqs[i]
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		select {
		case ch <- time.Time{}:
			close(done)
		case <-time.After(10 * time.Second): // never taken: let the goroutine go
		}
	}()
	return done
}

// harness wires a real Handler, Machine, app and captureRunner to fakes.
type harness struct {
	t      *testing.T
	h      *network.Handler
	m      *network.Machine
	store  *state.Store
	app    *app
	r      *captureRunner
	peer   *fakePeer
	ei     *fakeEI
	timers *fakeTimers
	// stable gets the session stability timers (testStableWait), so they do
	// not shift the indices of the other timers.
	stable *fakeTimers
	path   string
	ctx    context.Context // the daemon's root context
	cancel context.CancelFunc

	poke chan struct{}

	mu       sync.Mutex
	sessions []*fakeSession // handed out by open, in order; the last repeats
	last     *fakeSession   // the session open handed out most recently
	tokens   []string       // the token each open was given
	openErr  error
	opens    atomic.Int32
	dirs     []network.Direction
}

var hdLeft = capture.Zone{W: 1920, H: 1080}

// testStableWait is the harness's session stability window: a duration no
// other wait uses, so the fake clock can tell its timers apart.
const testStableWait = 10*time.Second + 7*time.Millisecond

func newHarness(t *testing.T, cfg *config.Config, sessions ...*fakeSession) *harness {
	t.Helper()
	if cfg.Host == "" {
		cfg.Host = "10.0.0.5"
	}
	if cfg.Name == "" {
		cfg.Name = "linux"
	}
	if cfg.Port == 0 {
		cfg.Port = 15100
	}
	if len(sessions) == 0 {
		sessions = []*fakeSession{newFakeSession(hdLeft)}
	}
	x := &harness{
		t:        t,
		h:        &network.Handler{LocalName: cfg.Name},
		m:        &network.Machine{},
		store:    state.NewStore(),
		ei:       newFakeEI(),
		timers:   &fakeTimers{},
		stable:   &fakeTimers{},
		path:     filepath.Join(t.TempDir(), "config.toml"),
		poke:     make(chan struct{}, 1),
		sessions: sessions,
	}
	for _, s := range sessions {
		s.poke = x.poke
	}
	x.peer = &fakePeer{poke: x.nudge}
	x.timers.poke = x.nudge
	x.stable.poke = x.nudge
	x.h.SetMachine(x.m)
	x.h.OnDirection = func(d network.Direction) {
		x.mu.Lock()
		x.dirs = append(x.dirs, d)
		x.mu.Unlock()
		x.nudge()
		x.store.Update(func(s *state.Snapshot) { s.Direction = directionState(d) })
	}
	snaps, cancelSub := x.store.Subscribe()
	go func() {
		for range snaps {
			x.nudge()
		}
	}()

	x.app = newApp(x.path, cfg, x.store)
	x.app.after = x.timers.after
	deps := captureDeps{
		probeDeps: probeDeps{
			open: func(_ context.Context, token string) (capture.Session, error) {
				x.opens.Add(1)
				x.mu.Lock()
				defer x.mu.Unlock()
				x.tokens = append(x.tokens, token)
				if x.openErr != nil {
					return nil, x.openErr
				}
				s := x.sessions[0]
				if len(x.sessions) > 1 {
					x.sessions = x.sessions[1:]
				}
				x.last = s
				return s, nil
			},
			dialEI: func(_ context.Context, fd int) (<-chan ei.Event, func() error, error) {
				s := x.current()
				s.record("dialEI(%d)", fd)
				return x.ei.events, func() error {
					s.record("closeEI")
					return nil
				}, nil
			},
		},
		after: func(d time.Duration) <-chan time.Time {
			if d == testStableWait {
				return x.stable.after(d)
			}
			return x.timers.after(d)
		},
		edgeWait:   5 * time.Second,
		stableWait: testStableWait,
	}
	ctx, cancel := context.WithCancel(context.Background())
	x.ctx, x.cancel = ctx, cancel
	x.r = newCaptureRunner(ctx, x.h, x.m, x.store, deps, x.app.captureSettings, x.app.saveCaptureToken, cfg.ControlWindows)
	x.h.OnMatrix = x.r.matrixChanged
	x.app.setCapture(x.r)
	t.Cleanup(func() {
		x.r.disconnected()
		cancel()
		x.r.wait()
		cancelSub()
	})
	return x
}

func (x *harness) nudge() {
	select {
	case x.poke <- struct{}{}:
	default:
	}
}

// current is the session open handed out most recently, or the one it will
// hand out first.
func (x *harness) current() *fakeSession {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.last != nil {
		return x.last
	}
	return x.sessions[0]
}

func (x *harness) connect() {
	x.r.connected(capturePeer{conn: x.peer, local: "linux", remote: "WINPC", remoteID: testRemoteID})
}

// waitUntil blocks until cond holds. Every fake nudges the harness after a
// change, so this needs no sleeps; the deadline only bounds a broken test.
func (x *harness) waitUntil(what string, cond func() bool) {
	x.t.Helper()
	deadline := time.After(5 * time.Second)
	for !cond() {
		select {
		case <-x.poke:
		case <-deadline:
			x.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func count(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (x *harness) waitCalls(s *fakeSession, prefix string, n int) {
	x.t.Helper()
	x.waitUntil(fmt.Sprintf("%d x %s", n, prefix), func() bool { return count(s.log(), prefix) >= n })
}

func (x *harness) waitDir(d network.Direction) {
	x.t.Helper()
	x.waitUntil("direction "+d.String(), func() bool {
		var got network.Direction
		x.h.Do(func() { got = x.m.Dir() })
		return got == d
	})
}

func (x *harness) lastError() string { return x.store.Get().LastError }

// sendLayout broadcasts a one-row machine layout the way MWB does: one
// Matrix packet per slot, flags on the last.
func sendLayout(h *network.Handler, names ...string) {
	for slot := uint32(1); slot <= 4; slot++ {
		n := ""
		if int(slot) <= len(names) {
			n = names[slot-1]
		}
		pkt := &protocol.Packet{Type: protocol.Matrix, Src: slot}
		pkt.SetMachineName(n)
		h.HandlePacket(pkt)
	}
}

func inOrder(t *testing.T, calls []string, prefixes ...string) {
	t.Helper()
	at := -1
	for _, p := range prefixes {
		i := -1
		for j := at + 1; j < len(calls); j++ {
			if strings.HasPrefix(calls[j], p) {
				i = j
				break
			}
		}
		if i < 0 {
			t.Fatalf("want %q after position %d in %v", p, at, calls)
		}
		at = i
	}
}

func TestRunnerWaitsForMatrixThenArmsRightEdge(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true})
	s := x.current()
	x.connect()

	// The runner asks for its give-up timer only once it is waiting.
	x.waitUntil("the edge wait to start", func() bool { return x.timers.count() == 1 })
	if n := x.opens.Load(); n != 0 {
		t.Fatalf("opened the portal %d times before the layout said where the peer is", n)
	}

	sendLayout(x.h, "linux", "WINPC")
	x.waitCalls(s, "Enable", 1)
	inOrder(t, s.log(), "Zones", "SetBarriers(set=9, (1920,0)-(1920,1079) id=1)", "EISFD", "dialEI(7)", "Enable")
	if strings.HasPrefix(x.lastError(), "capture:") {
		t.Errorf("LastError = %q after a good arm", x.lastError())
	}
}

func TestRunnerUsesControlEdgeOverride(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "left"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)
	inOrder(t, s.log(), "SetBarriers(set=9, (0,0)-(0,1079) id=1)", "EISFD", "Enable")
	if n := x.timers.count(); n != 0 {
		t.Errorf("waited for a layout (%d timers) despite control_edge", n)
	}
}

func TestRunnerReportsUnknownEdge(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true})
	s := x.current()
	sendLayout(x.h, "linux", "other", "WINPC") // WINPC is not next to us
	x.connect()
	x.waitUntil("the edge wait to start", func() bool { return x.timers.count() == 1 })
	x.timers.fire(0)
	x.waitUntil("LastError", func() bool { return x.lastError() != "" })

	if got, want := x.lastError(), "capture: cannot tell which edge leads to WINPC; set control_edge"; got != want {
		t.Errorf("LastError = %q, want %q", got, want)
	}
	if n := x.opens.Load(); n != 0 {
		t.Errorf("opened the portal %d times without an edge", n)
	}
	if has(s.log(), "Enable") {
		t.Errorf("armed without an edge: %v", s.log())
	}
}

// A layout that arrives after the give-up still arms, and clears the error.
func TestRunnerArmsWhenALateLayoutNamesTheEdge(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true})
	s := x.current()
	x.connect()
	x.waitUntil("the edge wait to start", func() bool { return x.timers.count() == 1 })
	x.timers.fire(0)
	x.waitUntil("LastError", func() bool { return x.lastError() != "" })

	sendLayout(x.h, "WINPC", "linux")
	x.waitCalls(s, "Enable", 1)
	inOrder(t, s.log(), "SetBarriers(set=9, (0,0)-(0,1079) id=1)", "Enable")
	x.waitUntil("LastError to clear", func() bool { return x.lastError() == "" })
}

func TestRunnerPersistsNewToken(t *testing.T) {
	s := newFakeSession(hdLeft)
	s.token = "t2"
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right", CaptureRestoreToken: "t1"}, s)
	x.connect()
	x.waitCalls(s, "Enable", 1)

	if len(x.tokens) != 1 || x.tokens[0] != "t1" {
		t.Errorf("open was given tokens %q, want [t1]", x.tokens)
	}
	b, err := os.ReadFile(x.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `capture_restore_token = "t2"`) {
		t.Errorf("saved config lacks the new token:\n%s", b)
	}
	if got := x.app.captureSettings().token; got != "t2" {
		t.Errorf("in-memory token = %q, want t2", got)
	}
}

// R11: no token back means the dialog's remember option was not ticked; the
// stale token must go, so the next start does not present a dead one.
func TestRunnerClearsTokenWhenNoneReturned(t *testing.T) {
	s := newFakeSession(hdLeft)
	s.token = ""
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right", CaptureRestoreToken: "t1"}, s)
	x.connect()
	x.waitCalls(s, "Enable", 1)

	b, err := os.ReadFile(x.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "capture_restore_token") {
		t.Errorf("saved config still has a token:\n%s", b)
	}
}

func TestRunnerConsentDenied(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	x.openErr = fmt.Errorf("capture: Start: %w", capture.ErrConsentDenied)
	x.connect()
	x.waitUntil("LastError", func() bool { return x.lastError() != "" })
	if got, want := x.lastError(), "capture: permission denied in the portal dialog"; got != want {
		t.Errorf("LastError = %q, want %q", got, want)
	}

	// A reconnect must not ask again. connected decides synchronously, so
	// "no session started" is checked directly rather than by racing a
	// goroutine to the opener.
	x.r.disconnected()
	x.connect()
	x.r.mu.Lock()
	started := x.r.cur != nil
	x.r.mu.Unlock()
	if started {
		t.Fatal("a reconnect after a denial started a capture session")
	}
	x.r.wait()
	if n := x.opens.Load(); n != 1 {
		t.Fatalf("opened %d times after a denial and a reconnect, want 1", n)
	}

	// Flipping the toggle on again is the user asking for the dialog.
	x.mu.Lock()
	x.openErr = nil
	x.mu.Unlock()
	if err := x.app.SetControlWindows(true); err != nil {
		t.Fatal(err)
	}
	x.waitCalls(x.current(), "Enable", 1)
	if n := x.opens.Load(); n != 2 {
		t.Errorf("opens = %d after SetControlWindows(true), want 2", n)
	}
}

func TestRunnerRearmsOnZonesChanged(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)
	before := len(s.log())

	s.signals <- capture.Signal{Kind: capture.ZonesChanged, ZoneSet: 10}
	x.waitCalls(s, "Enable", 2)
	tail := s.log()[before:]
	want := []string{"Disable", "Zones", "SetBarriers(set=9, (1920,0)-(1920,1079) id=1)", "Enable"}
	if strings.Join(tail, "|") != strings.Join(want, "|") {
		t.Errorf("re-arm calls = %v, want %v", tail, want)
	}
}

func TestRunnerRearmsOnDisplayChange(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)
	before := len(s.log())

	x.r.SetMapper(input.Mapper{})
	x.waitCalls(s, "Enable", 2)
	inOrder(t, s.log()[before:], "Disable", "Zones", "SetBarriers", "Enable")
}

// activate drives one capture into the peer: KWin's StartEmulating, then the
// portal's Activated just past the right edge of hdLeft.
func (x *harness) activate(s *fakeSession, id uint32, y float64) {
	x.t.Helper()
	x.ei.events <- ei.Event{Kind: ei.StartEmulating, Sequence: id}
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: id, X: 1925, Y: y}
	x.waitDir(network.DirHereRemote)
}

func TestRunnerTearsDownOnPeerLoss(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)
	x.activate(s, 5, 540)
	before := len(s.log())

	x.r.disconnected()

	done := make(chan struct{})
	go func() { x.r.wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a capture goroutine outlived the connection")
	}
	tail := s.log()[before:]
	inOrder(t, tail, "Release(5, 1918, ", "Disable", "Close", "closeEI")
	pk := x.peer.packets()
	if last := pk[len(pk)-1]; last.Type != protocol.HideMouse || last.Des != testRemoteID {
		t.Errorf("last packet = type %v des %#x, want HideMouse to %#x", last.Type, last.Des, testRemoteID)
	}
	x.h.Do(func() {
		if x.m.Capture != nil || x.m.Ctrl != nil || x.m.Dir() != network.DirLocal {
			t.Errorf("machine still attached after teardown: capture %v, ctrl %v, dir %v", x.m.Capture, x.m.Ctrl, x.m.Dir())
		}
	})
}

// A capture KWin started but whose signals are still queued when the link
// drops must still be released: the teardown feeds the queue to the machine
// before ending it.
func TestRunnerDrainsQueuedCaptureOnTeardown(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := newFakeSession(hdLeft)
	e := newFakeEI()
	a := &armedSession{
		sess:    s,
		events:  e.events,
		closeEI: func() error { s.record("closeEI"); return nil },
		ctl:     &sessionControl{s: s},
		edge:    input.EdgeRight,
		zone:    hdLeft,
		ctrl:    &network.Controller{Peer: x.peer, Des: testRemoteID, Mapper: zoneMapper(hdLeft)},
	}
	x.r.install(a)
	e.events <- ei.Event{Kind: ei.StartEmulating, Sequence: 5}
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 5, X: 1925, Y: 540}

	x.r.teardown(a, finalPeerLost)

	inOrder(t, s.log(), "Release(5, 1918, ", "Close", "closeEI")
}

func TestShutdownSendsByeBye(t *testing.T) {
	a := newApp("", &config.Config{Host: "10.0.0.5", Port: 15100}, state.NewStore())
	c := &recordingConn{closed: make(chan struct{})}
	if !a.adopt(c, 0) {
		t.Fatal("adopt refused a connection")
	}
	ctx, cancel := context.WithCancel(context.Background())
	go a.closeOnCancel(ctx)
	cancel()
	select {
	case <-c.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed after the root context ended")
	}
	got := c.events()
	want := []string{"send ByeBye src=4242 des=255", "close"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("connection saw %v, want %v", got, want)
	}
}

// recordingConn is a live connection as app sees it: it can send and close.
type recordingConn struct {
	mu     sync.Mutex
	log    []string
	closed chan struct{}
	once   sync.Once
}

func (c *recordingConn) SendPacket(p *protocol.Packet) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, fmt.Sprintf("send %v src=%d des=%d", typeName(p.Type), p.Src, p.Des))
	return nil
}
func (c *recordingConn) LocalMachineID() uint32 { return testLocalID }
func (c *recordingConn) Close() error {
	c.mu.Lock()
	c.log = append(c.log, "close")
	c.mu.Unlock()
	c.once.Do(func() { close(c.closed) })
	return nil
}
func (c *recordingConn) events() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.log...)
}

func typeName(t protocol.PackageType) string {
	switch t {
	case protocol.ByeBye:
		return "ByeBye"
	case protocol.HideMouse:
		return "HideMouse"
	case protocol.Keyboard:
		return "Keyboard"
	case protocol.Mouse:
		return "Mouse"
	}
	return fmt.Sprintf("type%d", t)
}

func TestToggleOffClosesSession(t *testing.T) {
	s, next := newFakeSession(hdLeft), newFakeSession(hdLeft)
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"}, s, next)
	x.connect()
	x.waitCalls(s, "Enable", 1)

	if err := x.app.SetControlWindows(false); err != nil {
		t.Fatal(err)
	}
	inOrder(t, s.log(), "Enable", "Disable", "Close", "closeEI")
	cfg, err := config.Load(x.path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlWindows {
		t.Error("config saved with control_windows = true after toggling off")
	}
	// The machine is latched off: a straggling activation is not entered.
	x.h.Do(func() {
		if x.m.Capture != nil {
			t.Error("machine still holds the closed session")
		}
	})

	// And on again builds a new session on the live connection.
	if err := x.app.SetControlWindows(true); err != nil {
		t.Fatal(err)
	}
	x.waitUntil("a second open", func() bool { return x.opens.Load() == 2 })
	x.waitCalls(next, "Enable", 1)
}

func TestRunnerNeverOpensWhenControlWindowsOff(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: false})
	sendLayout(x.h, "linux", "WINPC")
	x.connect()
	x.r.SetMapper(input.Mapper{})
	x.r.disconnected()
	x.connect()
	x.r.wait() // nothing may be running at all
	if n := x.opens.Load(); n != 0 {
		t.Fatalf("opened the portal %d times with control_windows = false", n)
	}
	if n := x.timers.count(); n != 0 {
		t.Fatalf("started %d timers with control_windows = false", n)
	}
}

// Disabled while nothing is captured means the backend gave up on an idle
// session; the machine leaves that to the runner, which re-enables after a
// back-off rather than at once.
func TestRunnerReenablesAfterIdleDisabled(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)

	s.signals <- capture.Signal{Kind: capture.Disabled}
	x.waitUntil("a retry timer", func() bool { return x.timers.count() == 1 })
	if count(s.log(), "Enable") != 1 {
		t.Fatalf("re-enabled before the back-off: %v", s.log())
	}
	if d := x.timers.durs[0]; d <= 0 {
		t.Errorf("back-off = %v, want a real delay", d)
	}
	x.timers.fire(0)
	x.waitCalls(s, "Enable", 2)
}

// A re-arm enables the barrier itself, so a re-enable still pending from an
// earlier idle Disabled must be dropped: a second Enable plus OnArmed would
// wipe the Machine's memory of released activations.
func TestRunnerRearmDropsPendingReenable(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)

	s.signals <- capture.Signal{Kind: capture.Disabled}
	x.waitUntil("a retry timer", func() bool { return x.timers.count() == 1 })
	s.signals <- capture.Signal{Kind: capture.ZonesChanged}
	x.waitCalls(s, "Enable", 2)

	// Offer the stale tick while the runner goes round its loop several
	// more times; it must never take it.
	taken := x.timers.fireAsync(0)
	for i := 3; i <= 10; i++ {
		s.signals <- capture.Signal{Kind: capture.ZonesChanged}
		x.waitCalls(s, "Enable", i)
	}
	select {
	case <-taken:
		t.Fatal("the runner acted on a re-enable the re-arm superseded")
	default:
	}
	if n := count(s.log(), "Enable"); n != 10 {
		t.Errorf("Enable called %d times, want 10 (one per arm)", n)
	}
}

// An arm that fails while the peer is still connected must not touch the
// direction: if Windows is driving this machine, it still is.
func TestRunnerFailedArmKeepsRemoteHere(t *testing.T) {
	s := newFakeSession(hdLeft)
	s.failed = []uint32{1} // the portal rejects the barrier
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"}, s)
	x.h.HandlePacket(&protocol.Packet{Type: protocol.MachineSwitched, Des: protocol.IDAll})
	x.waitDir(network.DirRemoteHere)

	x.connect()
	x.waitCalls(s, "Close", 1)
	x.r.wait()
	if !strings.HasPrefix(x.lastError(), "capture: ") {
		t.Errorf("LastError = %q, want a capture: failure", x.lastError())
	}
	x.h.Do(func() {
		if d := x.m.Dir(); d != network.DirRemoteHere {
			t.Errorf("Dir() = %v after a failed arm, want remote-here", d)
		}
	})
}

// The barrier is armed even while Windows drives this machine: the person
// here must be able to push their own pointer through it and take over.
func TestRunnerArmsWhileRemoteHere(t *testing.T) {
	s := newFakeSession(hdLeft)
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"}, s)
	x.h.HandlePacket(&protocol.Packet{Type: protocol.MachineSwitched, Des: protocol.IDAll})
	x.waitDir(network.DirRemoteHere)

	x.connect()
	x.waitCalls(s, "Enable", 1)
	x.h.Do(func() {
		if d := x.m.Dir(); d != network.DirRemoteHere {
			t.Errorf("Dir() = %v after arming, want remote-here", d)
		}
	})
}

// R10: the entry point and delta scaling use the screen the barrier sits on,
// not the whole desktop.
func TestRunnerControllerUsesTheArmedZone(t *testing.T) {
	left := capture.Zone{W: 1920, H: 1080}
	right := capture.Zone{X: 1920, W: 2560, H: 1440}
	s := newFakeSession(left, right)
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"}, s)
	x.connect()
	x.waitCalls(s, "Enable", 1)
	inOrder(t, s.log(), "SetBarriers(set=9, (4480,0)-(4480,1439) id=1)")

	x.ei.events <- ei.Event{Kind: ei.StartEmulating, Sequence: 3}
	s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 3, X: 4490, Y: 720}
	x.waitDir(network.DirHereRemote)

	pk := x.peer.packets()
	if len(pk) == 0 {
		t.Fatal("no entry packet")
	}
	entry := pk[0]
	zr := display.Rect{X: 1920, W: 2560, H: 1440}
	wantX, wantY := input.NewMapper(zr, zr).SwitchPoint(input.EdgeRight, 65509, 32767)
	if entry.Type != protocol.Mouse || entry.Des != testRemoteID || entry.Src != testLocalID {
		t.Fatalf("entry = type %v src %d des %#x, want Mouse %d -> %#x", entry.Type, entry.Src, entry.Des, testLocalID, testRemoteID)
	}
	if entry.Mouse.X != wantX || entry.Mouse.Y != wantY {
		t.Errorf("entry at (%d, %d), want (%d, %d) over the 2560x1440 zone", entry.Mouse.X, entry.Mouse.Y, wantX, wantY)
	}
}

// The ei connection dying ends the session; the runner builds a new one after
// a back-off instead of leaving reverse control dead until a reconnect.
func TestRunnerRebuildsAfterEIDisconnect(t *testing.T) {
	first, second := newFakeSession(hdLeft), newFakeSession(hdLeft)
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"}, first, second)
	x.connect()
	x.waitCalls(first, "Enable", 1)

	x.ei.events <- ei.Event{Kind: ei.Disconnected, Explanation: "gone"}
	x.waitCalls(first, "Close", 1)
	x.waitUntil("a rebuild timer", func() bool { return x.timers.count() == 1 })
	if n := x.opens.Load(); n != 1 {
		t.Fatalf("reopened before the back-off (%d opens)", n)
	}
	x.timers.fire(0)
	x.waitCalls(second, "Enable", 1)
}

// SetControlWindows needs somewhere to persist. (--fake mode is the exception,
// and is covered in app_test.go.)
func TestSetControlWindowsRefusedWithoutAConfig(t *testing.T) {
	a := newApp(filepath.Join(t.TempDir(), "config.toml"), nil, state.NewStore())
	if err := a.SetControlWindows(true); err == nil {
		t.Error("SetControlWindows succeeded with no config")
	}
	b := newApp("", &config.Config{Host: "h"}, state.NewStore())
	if err := b.SetControlWindows(true); err == nil {
		t.Error("SetControlWindows succeeded with nowhere to persist")
	}
}

// Shutdown while driving the peer: the capture is torn down first, on the
// live connection, so the peer gets the key-ups and HideMouse; only then the
// ByeBye and the close. Keys released on a closed socket would stay stuck on
// Windows.
func TestShutdownTearsDownCaptureBeforeByeBye(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	if !x.app.adopt(x.peer, 0) {
		t.Fatal("adopt refused the connection")
	}
	x.connect()
	x.waitCalls(s, "Enable", 1)
	x.activate(s, 5, 540)
	x.ei.events <- ei.Event{Kind: ei.Key, Key: 42, Pressed: true} // KEY_LEFTSHIFT held
	x.waitUntil("the key to reach the peer", func() bool { return count(x.peer.order(), "Keyboard") == 1 })

	// Hold the handler's lock while shutdown starts, so the capture teardown
	// (which needs it) cannot run yet. Shutdown must wait for it — visible as
	// the bounded wait's timer — rather than say ByeBye and close meanwhile.
	x.h.Do(func() {
		go x.app.closeOnCancel(x.ctx)
		x.cancel()
		x.waitUntil("shutdown to wait for the capture teardown, or to close", func() bool {
			return x.timers.count() == 1 || has(x.peer.order(), "close")
		})
		if o := x.peer.order(); has(o, "ByeBye") || has(o, "close") {
			t.Errorf("ByeBye/close before the capture teardown: %v", o)
		}
	})
	x.waitUntil("the connection to close", func() bool { return has(x.peer.order(), "close") })

	got := x.peer.order()
	inOrder(t, got, "Keyboard", "Keyboard", "HideMouse", "ByeBye", "close")
	if got[len(got)-1] != "close" {
		t.Errorf("sent after close: %v", got)
	}
	if count(got, "ByeBye") != 1 {
		t.Errorf("ByeBye sent %d times: %v", count(got, "ByeBye"), got)
	}
	if !has(s.log(), "Release(5, 1918, ") {
		t.Errorf("pointer not released on shutdown: %v", s.log())
	}
	// The connect loop's own teardown afterwards must not send anything more.
	x.r.disconnected()
	if after := x.peer.order(); len(after) != len(got) {
		t.Errorf("sent after close: %v", after[len(got):])
	}
}

// Arming alone does not start the rebuild back-off over: a session that arms
// and dies at once, again and again, is rebuilt ever more slowly. Without a
// remembered token every rebuild pops the consent dialog.
func TestRunnerRebuildBackoffGrowsWhenSessionsDieAtOnce(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"},
		newFakeSession(hdLeft), newFakeSession(hdLeft), newFakeSession(hdLeft), newFakeSession(hdLeft))
	x.connect()
	x.waitCalls(x.current(), "Enable", 1)

	for i := 0; i < 3; i++ {
		x.ei.events <- ei.Event{Kind: ei.Disconnected}
		x.waitUntil(fmt.Sprintf("rebuild timer %d", i+1), func() bool { return x.timers.count() == i+1 })
		x.timers.fire(i)
		x.waitUntil(fmt.Sprintf("arm %d", i+2), func() bool { return int(x.opens.Load()) == i+2 })
		x.waitCalls(x.current(), "Enable", 1)
	}
	want := []time.Duration{captureRetryBase, 2 * captureRetryBase, 4 * captureRetryBase}
	if got := x.timerDurs(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rebuild delays = %v, want %v (no reset by arming alone)", got, want)
	}
}

// A session that stays up for the stability window, or that has captured
// the pointer, worked: the next rebuild starts the back-off over.
func TestRunnerRebuildBackoffResetsAfterHealthySession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		healthy func(x *harness, s *fakeSession, n int)
	}{
		{"survived the window", func(x *harness, _ *fakeSession, n int) {
			x.waitUntil("the stability timer", func() bool { return x.stable.count() == n })
			x.stable.fire(n - 1)
		}},
		{"captured the pointer", func(x *harness, s *fakeSession, n int) {
			x.activate(s, uint32(n), 540)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"},
				newFakeSession(hdLeft), newFakeSession(hdLeft), newFakeSession(hdLeft), newFakeSession(hdLeft))
			x.connect()
			x.waitCalls(x.current(), "Enable", 1)

			// Two quick deaths grow the back-off.
			for i := 0; i < 2; i++ {
				x.ei.events <- ei.Event{Kind: ei.Disconnected}
				x.waitUntil("a rebuild timer", func() bool { return x.timers.count() == i+1 })
				x.timers.fire(i)
				x.waitUntil("the rebuild", func() bool { return int(x.opens.Load()) == i+2 })
				x.waitCalls(x.current(), "Enable", 1)
			}
			if d := x.stable.durations(); len(d) == 0 || d[0] != testStableWait {
				t.Fatalf("stability timers = %v, want the configured window", d)
			}

			// The third session proves itself, then dies.
			tc.healthy(x, x.current(), 3)
			x.ei.events <- ei.Event{Kind: ei.Disconnected}
			x.waitUntil("the third rebuild timer", func() bool { return x.timers.count() == 3 })
			want := []time.Duration{captureRetryBase, 2 * captureRetryBase, captureRetryBase}
			if got := x.timerDurs(); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("rebuild delays = %v, want %v", got, want)
			}
		})
	}
}

// The portal goes away for good while reverse control was working. Each
// rebuild that finds it missing says so with the scenario 8 message, not
// "session ended", and the retries settle at the capped back-off. When the
// portal comes back, the next rebuild arms and the message clears.
func TestRebuildReportsPortalGoneForGood(t *testing.T) {
	first, good := newFakeSession(hdLeft), newFakeSession(hdLeft)
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"}, first, good)
	x.connect()
	x.waitCalls(first, "Enable", 1)

	x.ei.events <- ei.Event{Kind: ei.Disconnected}
	x.waitUntil("rebuild timer 1", func() bool { return x.timers.count() == 1 })
	if got := x.lastError(); got != captureLostMsg {
		t.Fatalf("LastError = %q right after the loss, want %q", got, captureLostMsg)
	}
	x.setOpenErr(fmt.Errorf("%w: org.freedesktop.DBus.Error.ServiceUnknown", capture.ErrPortalUnavailable))
	const attempts = 7
	for i := 0; i < attempts; i++ {
		x.timers.fire(i)
		x.waitUntil(fmt.Sprintf("rebuild timer %d", i+2), func() bool { return x.timers.count() == i+2 })
		if got := x.lastError(); got != capturePortalMissingMsg {
			t.Fatalf("LastError = %q after attempt %d, want %q", got, i+1, capturePortalMissingMsg)
		}
	}
	durs := x.timerDurs()
	for _, d := range durs[len(durs)-3:] {
		if d != captureRetryMax {
			t.Errorf("rebuild delays = %v, want them to settle at %v", durs, captureRetryMax)
			break
		}
	}

	x.setOpenErr(nil)
	x.timers.fire(attempts)
	x.waitCalls(good, "Enable", 1)
	x.waitUntil("LastError to clear", func() bool { return x.lastError() == "" })
}

// The re-Enable back-off after Disabled grows while the portal keeps
// disabling, and starts over after a successful re-arm.
func TestRunnerReenableBackoffResetsAfterRearm(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)

	s.signals <- capture.Signal{Kind: capture.Disabled}
	x.waitUntil("retry timer 1", func() bool { return x.timers.count() == 1 })
	x.timers.fire(0)
	x.waitCalls(s, "Enable", 2)

	s.signals <- capture.Signal{Kind: capture.Disabled}
	x.waitUntil("retry timer 2", func() bool { return x.timers.count() == 2 })
	s.signals <- capture.Signal{Kind: capture.ZonesChanged}
	x.waitCalls(s, "Enable", 3)

	s.signals <- capture.Signal{Kind: capture.Disabled}
	x.waitUntil("retry timer 3", func() bool { return x.timers.count() == 3 })
	x.timers.mu.Lock()
	durs := append([]time.Duration(nil), x.timers.durs...)
	x.timers.mu.Unlock()
	want := []time.Duration{captureRetryBase, 2 * captureRetryBase, captureRetryBase}
	if fmt.Sprint(durs) != fmt.Sprint(want) {
		t.Errorf("re-enable delays = %v, want %v", durs, want)
	}
}

// wedgedConn is a connection whose writer is stuck: every send blocks until
// the socket is closed, as when the peer stops reading and the kernel buffer
// is full.
type wedgedConn struct {
	mu     sync.Mutex
	trace  []string
	closed chan struct{}
	once   sync.Once
	poke   func()
}

func newWedgedConn(poke func()) *wedgedConn {
	return &wedgedConn{closed: make(chan struct{}), poke: poke}
}

func (c *wedgedConn) SendPacket(p *protocol.Packet) error {
	c.mu.Lock()
	c.trace = append(c.trace, typeName(p.Type))
	c.mu.Unlock()
	if c.poke != nil {
		c.poke()
	}
	<-c.closed
	return errors.New("use of closed network connection")
}
func (c *wedgedConn) LocalMachineID() uint32 { return testLocalID }
func (c *wedgedConn) Close() error {
	c.mu.Lock()
	c.trace = append(c.trace, "close")
	c.mu.Unlock()
	c.once.Do(func() { close(c.closed) })
	if c.poke != nil {
		c.poke()
	}
	return nil
}
func (c *wedgedConn) order() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.trace...)
}

// With the capture wait timed out because the handler is wedged, the ByeBye
// must not stand between shutdown and the close: the close is what frees the
// stuck writer.
func TestShutdownClosesAWedgedConnAfterTheCaptureWaitTimesOut(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	conn := newWedgedConn(x.nudge)
	if !x.app.adopt(conn, 0) {
		t.Fatal("adopt refused the connection")
	}
	x.r.connected(capturePeer{conn: conn, local: "linux", remote: "WINPC", remoteID: testRemoteID})
	x.waitCalls(s, "Enable", 1)

	// The handler's lock stands in for a ReceiveLoop stuck in a send.
	x.h.Do(func() {
		go x.app.closeOnCancel(x.ctx)
		x.cancel()
		x.waitUntil("the capture wait", func() bool { return x.timers.count() == 1 })
		x.timers.fire(0) // the capture teardown took too long
		x.waitUntil("the ByeBye wait", func() bool { return x.timers.count() == 2 })
		x.timers.fire(1) // and the ByeBye is stuck behind the wedged writer
		x.waitUntil("the close", func() bool { return has(conn.order(), "close") })
	})
	// The abandoned ByeBye may still be attempted after the close; on a
	// closed socket that fails without writing, which is all this path
	// promises. The ordered path is TestShutdownTearsDownCaptureBeforeByeBye.
}

// Without reverse control a wedged heartbeat writer must not hang shutdown
// either.
func TestShutdownClosesAWedgedConnWithoutCapture(t *testing.T) {
	timers := &fakeTimers{}
	poke := make(chan struct{}, 1)
	nudge := func() {
		select {
		case poke <- struct{}{}:
		default:
		}
	}
	timers.poke = nudge
	a := newApp("", &config.Config{Host: "10.0.0.5", Port: 15100}, state.NewStore())
	a.after = timers.after
	conn := newWedgedConn(nudge)
	if !a.adopt(conn, 0) {
		t.Fatal("adopt refused the connection")
	}
	go func() { _ = conn.SendPacket(&protocol.Packet{Type: protocol.HeartbeatEx}) }() // the wedged writer

	ctx, cancel := context.WithCancel(context.Background())
	go a.closeOnCancel(ctx)
	cancel()
	deadline := time.After(5 * time.Second)
	for timers.count() < 1 {
		select {
		case <-poke:
		case <-deadline:
			t.Fatal("shutdown never started waiting for the ByeBye")
		}
	}
	timers.fire(0)
	select {
	case <-conn.closed:
	case <-deadline:
		t.Fatalf("connection never closed: %v", conn.order())
	}
}

// A capture that started on the old barrier and is still queued when the
// layout changes must not drive the peer through the moved barrier: the
// re-arm feeds it to the machine first, which releases it once, and the
// fresh arm must not forget that.
func TestRunnerRearmDrainsQueuedCaptureFirst(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)

	// Queue all three while holding the handler, so nothing is handled
	// before everything is queued. Activated sits behind ZonesChanged on the
	// portal queue. The pump picks either queue first, which covers both
	// cases: StartEmulating handled before the re-arm (the capture is
	// already held when the barrier moves), or drained by it. Either way the
	// capture must be released once and never entered.
	x.h.Do(func() {
		s.signals <- capture.Signal{Kind: capture.ZonesChanged}
		x.ei.events <- ei.Event{Kind: ei.StartEmulating, Sequence: 7}
		s.signals <- capture.Signal{Kind: capture.Activated, ActivationID: 7, X: 1925, Y: 540}
	})
	x.waitCalls(s, "Enable", 2)
	x.waitUntil("the queue to empty", func() bool { return len(s.signals) == 0 && len(x.ei.events) == 0 })
	// One more round trip through the pump, so anything it read is handled.
	s.signals <- capture.Signal{Kind: capture.ZonesChanged}
	x.waitCalls(s, "Enable", 3)

	x.h.Do(func() {
		if d := x.m.Dir(); d != network.DirLocal {
			t.Errorf("Dir() = %v after the re-arm, want local", d)
		}
	})
	if n := count(s.log(), "Release(7, "); n != 1 {
		t.Errorf("activation 7 released %d times, want 1: %v", n, s.log())
	}
	if pk := x.peer.packets(); len(pk) != 0 {
		t.Errorf("the stale capture drove the peer: %d packets, first type %v", len(pk), pk[0].Type)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, d := range x.dirs {
		if d == network.DirHereRemote {
			t.Errorf("entered the peer: directions %v", x.dirs)
		}
	}
}

// The property the applet binds follows every toggle, not only the config at
// startup.
func TestSetControlWindowsPublishesToTheSnapshot(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	if !x.store.Get().ControlWindows {
		t.Fatal("ControlWindows not published at startup")
	}
	if err := x.app.SetControlWindows(false); err != nil {
		t.Fatal(err)
	}
	if x.store.Get().ControlWindows {
		t.Error("ControlWindows still published after turning it off")
	}
	if err := x.app.SetControlWindows(true); err != nil {
		t.Fatal(err)
	}
	if !x.store.Get().ControlWindows {
		t.Error("ControlWindows not published after turning it on")
	}
}

// ---- Failure handling (task 9): the pointer is never lost. ----

func (x *harness) openTokens() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]string(nil), x.tokens...)
}

func (x *harness) setOpenErr(err error) {
	x.mu.Lock()
	x.openErr = err
	x.mu.Unlock()
}

func (x *harness) timerDurs() []time.Duration {
	x.timers.mu.Lock()
	defer x.timers.mu.Unlock()
	return append([]time.Duration(nil), x.timers.durs...)
}

// holdKey presses KEY_LEFTSHIFT on the peer and waits for it to arrive.
func (x *harness) holdKey() {
	x.t.Helper()
	n := count(x.peer.order(), "Keyboard")
	x.ei.events <- ei.Event{Kind: ei.Key, Key: 42, Pressed: true}
	x.waitUntil("the key to reach the peer", func() bool { return count(x.peer.order(), "Keyboard") == n+1 })
}

func (x *harness) wantLocalAndDetached() {
	x.t.Helper()
	x.h.Do(func() {
		if d := x.m.Dir(); d != network.DirLocal {
			x.t.Errorf("Dir() = %v, want local", d)
		}
	})
}

// Scenario 1: the ei connection drops while we drive the peer (the portal
// backend crashed, the compositor restarted). Held keys come up, the peer's
// cursor is hidden, the capture is released and the session closed; then a
// new session is opened with the stored token and armed. LastError says
// reverse control is down in between, and clears once it is back.
func TestEIDisconnectReleasesAndReopens(t *testing.T) {
	first, second := newFakeSession(hdLeft), newFakeSession(hdLeft)
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right", CaptureRestoreToken: "tok-123"}, first, second)
	x.connect()
	x.waitCalls(first, "Enable", 1)
	x.activate(first, 5, 540)
	x.holdKey()

	x.ei.events <- ei.Event{Kind: ei.Disconnected, Explanation: "portal backend gone"}
	x.waitCalls(first, "Close", 1)
	x.waitUntil("a rebuild timer", func() bool { return x.timers.count() == 1 })

	inOrder(t, x.peer.order(), "Keyboard", "Keyboard", "HideMouse")
	if last := x.peer.packets()[len(x.peer.packets())-1]; last.Type != protocol.HideMouse {
		t.Errorf("last packet %v, want HideMouse", typeName(last.Type))
	}
	inOrder(t, first.log(), "Release(5, 1918, ", "Close", "closeEI")
	x.wantLocalAndDetached()
	down := x.lastError()
	if !strings.HasPrefix(down, "capture: ") {
		t.Errorf("LastError = %q while reverse control is down, want a capture: message", down)
	}
	if n := x.opens.Load(); n != 1 {
		t.Fatalf("reopened before the back-off (%d opens)", n)
	}

	x.timers.fire(0)
	x.waitCalls(second, "Enable", 1)
	inOrder(t, second.log(), "Zones", "SetBarriers", "EISFD", "dialEI", "Enable")
	if got := x.openTokens(); len(got) != 2 || got[1] != "tok-123" {
		t.Errorf("open tokens = %q, want the stored token again", got)
	}
	x.waitUntil("LastError to clear", func() bool { return x.lastError() == "" })

	// And the new session drives the peer.
	x.activate(second, 6, 300)
}

// Scenario 1, continued: the portal may still be restarting when the rebuild
// runs. A failed open or arm is retried with a growing back-off instead of
// leaving reverse control dead until a reconnect, and LastError is set once
// for the outage, not rewritten by every failed attempt.
func TestRebuildRetriesTransientFailures(t *testing.T) {
	first, rejected, good := newFakeSession(hdLeft), newFakeSession(hdLeft), newFakeSession(hdLeft)
	rejected.failed = []uint32{captureBarrierID}
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"}, first, rejected, good)
	x.connect()
	x.waitCalls(first, "Enable", 1)

	x.ei.events <- ei.Event{Kind: ei.Disconnected}
	x.waitUntil("rebuild timer 1", func() bool { return x.timers.count() == 1 })
	down := x.lastError()
	if down == "" {
		t.Fatal("no LastError after the session died")
	}

	// The portal is still coming back up and does not answer in time. (A
	// portal that is missing outright is TestRebuildReportsPortalGoneForGood.)
	x.setOpenErr(fmt.Errorf("capture: read the InputCapture portal version: %w", context.DeadlineExceeded))
	x.timers.fire(0)
	x.waitUntil("rebuild timer 2", func() bool { return x.timers.count() == 2 })
	x.setOpenErr(nil)

	// It is up, but the first arm fails.
	x.timers.fire(1)
	x.waitCalls(rejected, "Close", 1)
	x.waitUntil("rebuild timer 3", func() bool { return x.timers.count() == 3 })
	if got := x.lastError(); got != down {
		t.Errorf("LastError = %q after failed retries, want it left at %q", got, down)
	}

	x.timers.fire(2)
	x.waitCalls(good, "Enable", 1)
	x.waitUntil("LastError to clear", func() bool { return x.lastError() == "" })
	want := []time.Duration{captureRetryBase, 2 * captureRetryBase, 4 * captureRetryBase}
	if got := x.timerDurs(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rebuild delays = %v, want %v", got, want)
	}
	if n := x.opens.Load(); n != 4 {
		t.Errorf("opens = %d, want 4 (first, failed, rejected, good)", n)
	}
}

// A refusal in the consent dialog during a rebuild is the user's answer, not
// a transient failure: it latches like a first refusal, and nothing retries.
func TestRebuildStopsOnConsentDenied(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)

	x.ei.events <- ei.Event{Kind: ei.Disconnected}
	x.waitUntil("a rebuild timer", func() bool { return x.timers.count() == 1 })
	x.setOpenErr(fmt.Errorf("capture: Start: %w", capture.ErrConsentDenied))
	x.timers.fire(0)
	done := make(chan struct{})
	go func() { x.r.wait(); close(done) }()
	select {
	case <-done: // the session goroutine gave up
	case <-time.After(5 * time.Second):
		t.Fatalf("the session kept retrying after a refusal: %d timers", x.timers.count())
	}

	if got := x.lastError(); got != captureDeniedMsg {
		t.Errorf("LastError = %q, want %q", got, captureDeniedMsg)
	}
	if n := x.timers.count(); n != 1 {
		t.Errorf("%d timers after a refusal, want no retry", n)
	}
	if n := x.opens.Load(); n != 2 {
		t.Errorf("opens = %d, want 2", n)
	}
}

// Scenario 2 through the runner: Disabled while we drive the peer is handled
// by the Machine, which re-enables at once. The runner must not add its own
// back-off re-enable on top, and the next crossing captures again.
func TestRunnerDisabledWhileControllingEnablesOnce(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)
	x.activate(s, 5, 540)

	s.signals <- capture.Signal{Kind: capture.Disabled}
	x.waitDir(network.DirLocal)
	// Crossing again goes through the same pump, after the Disabled.
	x.activate(s, 6, 540)

	if n := count(s.log(), "Enable"); n != 2 {
		t.Errorf("Enable called %d times, want 2 (the arm, then one after Disabled): %v", n, s.log())
	}
	if n := x.timers.count(); n != 0 {
		t.Errorf("started %d re-enable timers for a Disabled the Machine handled", n)
	}
	if has(s.log(), "Release(5") {
		t.Errorf("released a capture the portal had already ended: %v", s.log())
	}
	if count(x.peer.order(), "HideMouse") != 1 {
		t.Errorf("packets %v, want one HideMouse for the ended capture", x.peer.order())
	}
}

// Scenario 2 as KWin 6.8 delivers Meta+Shift+Escape: StopEmulating, then
// Deactivated. The pointer comes back, nothing is released or re-enabled,
// and crossing the edge again captures again.
func TestRunnerEscapeHatchReturnsAndCapturesAgain(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)
	x.activate(s, 5, 540)

	x.ei.events <- ei.Event{Kind: ei.StopEmulating}
	s.signals <- capture.Signal{Kind: capture.Deactivated, ActivationID: 5}
	x.waitDir(network.DirLocal)
	if o := x.peer.order(); o[len(o)-1] != "HideMouse" {
		t.Errorf("packets %v, want HideMouse last", o)
	}

	x.activate(s, 6, 540)
	if n := count(s.log(), "Enable"); n != 1 {
		t.Errorf("Enable called %d times, want only the arm: %v", n, s.log())
	}
	if has(s.log(), "Release") || has(s.log(), "Disable") {
		t.Errorf("escape hatch touched the session: %v", s.log())
	}
}

// Scenario 3: the link to the peer drops while we drive it, so every send
// fails. Leaving the peer is best effort; the capture is still released at
// the return point, the barrier disarmed and the session closed, and the
// next handshake opens a fresh one.
func TestPeerLostDuringControlStillReleases(t *testing.T) {
	s, next := newFakeSession(hdLeft), newFakeSession(hdLeft)
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"}, s, next)
	x.connect()
	x.waitCalls(s, "Enable", 1)
	x.activate(s, 5, 540)
	x.holdKey()
	before := len(s.log())

	x.peer.setFail(true)
	x.ei.events <- ei.Event{Kind: ei.Motion, DX: 3}
	x.waitUntil("the failed send", func() bool { return count(x.peer.order(), "Mouse") == 2 })
	// What ReceiveLoop does when the socket dies, then connectLoop.
	x.h.Do(func() { x.m.OnPeerLost() })
	x.r.disconnected()

	tail := s.log()[before:]
	inOrder(t, tail, "Release(5, 1918, ", "Disable", "Close", "closeEI")
	if n := count(tail, "Release("); n != 1 {
		t.Errorf("released %d times, want 1: %v", n, tail)
	}
	inOrder(t, x.peer.order(), "Keyboard", "Keyboard", "HideMouse") // attempted, though failing
	x.wantLocalAndDetached()
	x.h.Do(func() {
		if x.m.Capture != nil || x.m.Ctrl != nil {
			t.Error("machine still attached to the closed session")
		}
	})

	x.peer.setFail(false)
	x.connect()
	x.waitCalls(next, "Enable", 1)
}

// Scenario 7: the outputs change while we drive the peer (a monitor is
// unplugged). The runner comes home first, exactly as if the peer had been
// lost, then places the barrier again and re-arms.
func TestZonesChangedWhileControlling(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.peer.mirror = func(typ string) { s.record("peer %s", typ) }
	x.connect()
	x.waitCalls(s, "Enable", 1)
	x.activate(s, 5, 540)
	before := len(s.log())

	s.signals <- capture.Signal{Kind: capture.ZonesChanged, ZoneSet: 10}
	x.waitCalls(s, "Enable", 2)

	tail := s.log()[before:]
	inOrder(t, tail, "peer HideMouse", "Release(5, 1918, ", "Disable", "Zones", "SetBarriers", "Enable")
	x.wantLocalAndDetached()
	if strings.HasPrefix(x.lastError(), "capture:") {
		t.Errorf("LastError = %q after a good re-arm", x.lastError())
	}
}

// recordingMouse is the injection side, to show the receive direction still
// works.
type recordingMouse struct {
	mu    sync.Mutex
	moves int
}

func (m *recordingMouse) MoveTo(int32, int32) error {
	m.mu.Lock()
	m.moves++
	m.mu.Unlock()
	return nil
}
func (m *recordingMouse) ButtonDown(uint16) error { return nil }
func (m *recordingMouse) ButtonUp(uint16) error   { return nil }
func (m *recordingMouse) Wheel(int32) error       { return nil }

// Scenario 8: no InputCapture portal (X11, Plasma before 6.1, another
// desktop). control_windows stays accepted, LastError says why it cannot
// work, nothing retries, and Windows can still drive this machine.
func TestPortalUnavailableIsReportedNotFatal(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	mouse := &recordingMouse{}
	x.h.Mouse = mouse
	x.setOpenErr(fmt.Errorf("%w: org.freedesktop.DBus.Error.InvalidArgs: No such interface “org.freedesktop.portal.InputCapture”",
		capture.ErrPortalUnavailable))
	x.connect()
	x.waitUntil("LastError", func() bool { return x.lastError() != "" })
	x.r.wait()

	if got := x.lastError(); got != "capture: input capture portal not available (Plasma 6.1+ on Wayland)" {
		t.Errorf("LastError = %q", got)
	}
	if !x.store.Get().ControlWindows {
		t.Error("control_windows switched off by a missing portal")
	}
	if n := x.timers.count(); n != 0 {
		t.Errorf("%d retry timers for a missing portal", n)
	}

	pkt := &protocol.Packet{Type: protocol.Mouse, Src: testRemoteID, Des: testLocalID}
	pkt.Mouse.X, pkt.Mouse.Y, pkt.Mouse.DwFlags = 30000, 30000, protocol.WM_MOUSEMOVE
	x.h.HandlePacket(pkt)
	x.waitDir(network.DirRemoteHere)
	mouse.mu.Lock()
	moves := mouse.moves
	mouse.mu.Unlock()
	if moves != 1 {
		t.Errorf("injected %d moves, want 1", moves)
	}
	if has(x.peer.order(), "close") {
		t.Error("the connection was closed over a missing portal")
	}
}

// Scenario 9: SIGTERM while we drive the peer. The peer's last packets are
// the HideMouse that hands it back and then the ByeBye, and the capture is
// released before the session closes — whether or not the link still
// carries packets.
func TestShutdownWhileControlling(t *testing.T) {
	for _, dead := range []bool{false, true} {
		t.Run(fmt.Sprintf("dead link %v", dead), func(t *testing.T) {
			x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
			s := x.current()
			if !x.app.adopt(x.peer, 0) {
				t.Fatal("adopt refused the connection")
			}
			x.connect()
			x.waitCalls(s, "Enable", 1)
			x.activate(s, 5, 540)
			x.peer.setFail(dead)

			// Hold the handler while shutdown starts, so the capture
			// teardown (which needs it) is slow: shutdown must wait for
			// it, not say ByeBye and close meanwhile.
			x.h.Do(func() {
				go x.app.closeOnCancel(x.ctx)
				x.cancel()
				x.waitUntil("shutdown to start a bounded wait", func() bool { return x.timers.count() == 1 })
				if d := x.timerDurs()[0]; d != captureShutdownWait {
					t.Errorf("shutdown's first wait is %v, want the capture teardown's %v: it went for the ByeBye first", d, captureShutdownWait)
				}
			})
			x.waitUntil("the connection to close", func() bool { return has(x.peer.order(), "close") })

			var types []string
			for _, p := range x.peer.packets() {
				types = append(types, typeName(p.Type))
			}
			if n := len(types); n < 2 || types[n-2] != "HideMouse" || types[n-1] != "ByeBye" {
				t.Errorf("packets %v, want them to end HideMouse, ByeBye", types)
			}
			inOrder(t, s.log(), "Release(5, 1918, ", "Disable", "Close")
			x.wantLocalAndDetached()
		})
	}
}

// The applet's hints match the daemon's messages exactly or by a prefix
// only the daemon uses; this keeps the two from drifting apart.
func TestAppletHintsMatchDaemonMessages(t *testing.T) {
	qml, err := os.ReadFile(filepath.Join("..", "..", "plasmoid", "contents", "ui", "FullRepresentation.qml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{captureDeniedMsg, capturePortalMissingMsg, captureNoEdgePrefix, captureSharedEdgePrefix} {
		if !strings.Contains(string(qml), `"`+msg+`"`) {
			t.Errorf("the applet does not match %q", msg)
		}
	}
	if strings.Contains(string(qml), `indexOf("permission denied")`) {
		t.Error("the consent hint still matches any error containing \"permission denied\"")
	}
	shared := captureFailure("place the barrier", fmt.Errorf("%w: 2 outputs reach the right edge", capture.ErrNoOuterEdge))
	if !strings.HasPrefix(shared, captureSharedEdgePrefix) {
		t.Errorf("shared-edge failure %q lacks the prefix the applet matches", shared)
	}
}

// The Controller the runner builds re-enters through Handler.Do for key
// repeat; without the seam a held key would type only once on Windows.
func TestRunnerWiresKeyRepeatThroughDo(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right"})
	s := x.current()
	x.connect()
	x.waitCalls(s, "Enable", 1)
	x.h.Do(func() {
		if x.m.Ctrl == nil || x.m.Ctrl.Do == nil {
			t.Error("the session's Controller has no Do seam; key repeat is off")
		}
	})
}

// A bad control_edge no longer stops the daemon from starting; with reverse
// control on, the runner reports it as a capture: LastError and opens no
// portal session.
func TestRunnerReportsInvalidControlEdge(t *testing.T) {
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "sideways"})
	x.connect()
	want := `capture: control_edge: unknown edge "sideways" (want left, right, top or bottom)`
	x.waitUntil("LastError", func() bool { return x.lastError() != "" })
	if got := x.lastError(); got != want {
		t.Errorf("LastError = %q, want %q", got, want)
	}
	if n := len(x.openTokens()); n != 0 {
		t.Errorf("opened %d portal sessions with an invalid edge", n)
	}
}

// lockedBuffer is a bytes.Buffer safe for slog writes from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureSlog routes slog to a buffer for one test.
func captureSlog(t *testing.T) *lockedBuffer {
	t.Helper()
	b := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

// A version 1 portal (Plasma 6.1 to 6.6) has no restore tokens at all, so
// telling the user to tick a remember option that does not exist is wrong.
func TestNoTokenNoteMatchesThePortalVersion(t *testing.T) {
	for _, tc := range []struct {
		version   uint32
		want, not string
	}{
		{1, "this Plasma version cannot remember the approval; the permission dialog appears on each connection", "tick the remember option"},
		{2, "tick the remember option", "cannot remember"},
	} {
		logs := captureSlog(t)
		r := &captureRunner{saveToken: func(string) error { return nil }}
		s := newFakeSession(hdLeft)
		s.token, s.version = "", tc.version
		r.persistToken("", s)
		out := logs.String()
		if !strings.Contains(out, "level=INFO") || !strings.Contains(out, tc.want) || strings.Contains(out, tc.not) {
			t.Errorf("version %d: log = %q, want an info line saying %q", tc.version, out, tc.want)
		}
	}
}

// The user approved the dialog (and ticked remember) just as the daemon was
// shutting down: the session is closed unused, but the approval must not be
// thrown away, or the dialog comes back on the next start.
func TestTokenApprovedDuringShutdownIsSaved(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newFakeSession(hdLeft)
	s.token = "approved-at-shutdown"
	var saved []string
	r := &captureRunner{
		store:     state.NewStore(),
		settings:  func() captureSettings { return captureSettings{token: "old"} },
		saveToken: func(tok string) error { saved = append(saved, tok); return nil },
	}
	r.deps.open = func(context.Context, string) (capture.Session, error) {
		cancel() // shutdown lands while the dialog is up
		return s, nil
	}

	a, err := r.open(ctx, false)
	if err == nil || a != nil {
		t.Fatalf("open = %v, %v; want the cancelled context's error", a, err)
	}
	if len(saved) != 1 || saved[0] != "approved-at-shutdown" {
		t.Errorf("saved tokens = %q, want the new one", saved)
	}
	if !has(s.log(), "Close") {
		t.Error("the unused session was not closed")
	}
}

// windows_screen reaches the Controller of a new session, and a change made
// from the widget reaches the live one, is published and is persisted.
func TestWindowsScreenReachesTheController(t *testing.T) {
	s := newFakeSession(hdLeft)
	x := newHarness(t, &config.Config{ControlWindows: true, ControlEdge: "right", WindowsScreen: "2560x1440"}, s)
	if got := x.store.Get().WindowsScreen; got != "2560x1440" {
		t.Errorf("WindowsScreen published at startup = %q, want 2560x1440", got)
	}
	x.connect()
	x.waitCalls(s, "Enable", 1)
	aspect := func() float64 {
		var v float64
		x.h.Do(func() { v = x.m.Ctrl.PeerAspect })
		return v
	}
	if got := aspect(); got != 2560.0/1440 {
		t.Errorf("PeerAspect of the new session = %v, want %v", got, 2560.0/1440)
	}

	if err := x.app.SetWindowsScreen("4480x1440"); err != nil {
		t.Fatal(err)
	}
	if got := aspect(); got != 4480.0/1440 {
		t.Errorf("PeerAspect after SetWindowsScreen = %v, want %v", got, 4480.0/1440)
	}
	if got := x.store.Get().WindowsScreen; got != "4480x1440" {
		t.Errorf("WindowsScreen published = %q, want 4480x1440", got)
	}
	if got := x.app.cfg.WindowsScreen; got != "4480x1440" {
		t.Errorf("config WindowsScreen = %q, want 4480x1440", got)
	}

	if err := x.app.SetWindowsScreen("wide"); err == nil {
		t.Error("SetWindowsScreen accepted an unreadable size")
	}
	if err := x.app.SetWindowsScreen(""); err != nil {
		t.Errorf("SetWindowsScreen(\"\") = %v, want the 16:9 default back", err)
	}
	if got := aspect(); got != 0 {
		t.Errorf("PeerAspect after clearing = %v, want 0 (the default)", got)
	}
}
