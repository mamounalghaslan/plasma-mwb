//go:build linux

// internal/network/direction_test.go
package network

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/capture"
	"github.com/mamounalghaslan/plasma-mwb/internal/capture/ei"
	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
	"github.com/mamounalghaslan/plasma-mwb/internal/protocol"
)

// capCall is one recorded CaptureControl call.
type capCall struct {
	op   string // "enable", "disable" or "release"
	id   uint32
	x, y float64
}

// fakeCapture records every CaptureControl call in order.
type fakeCapture struct {
	calls []capCall
}

func (f *fakeCapture) Enable() error {
	f.calls = append(f.calls, capCall{op: "enable"})
	return nil
}

func (f *fakeCapture) Disable() error {
	f.calls = append(f.calls, capCall{op: "disable"})
	return nil
}

func (f *fakeCapture) Release(id uint32, x, y float64) error {
	f.calls = append(f.calls, capCall{op: "release", id: id, x: x, y: y})
	return nil
}

func (f *fakeCapture) ops() []string {
	out := []string{}
	for _, c := range f.calls {
		out = append(out, c.op)
	}
	return out
}

func (f *fakeCapture) releases() []capCall {
	var out []capCall
	for _, c := range f.calls {
		if c.op == "release" {
			out = append(out, c)
		}
	}
	return out
}

var (
	// originZone is the brief's reference screen.
	originZone = capture.Zone{W: 1920, H: 1080}
	// offsetZone is a screen that does not start at the compositor origin,
	// as every non-leftmost output in a real layout does.
	offsetZone = capture.Zone{W: 1920, H: 1080, X: 2000, Y: 100}
)

func zoneRect(z capture.Zone) display.Rect {
	return display.Rect{X: int(z.X), Y: int(z.Y), W: int(z.W), H: int(z.H)}
}

func zoneMapper(z capture.Zone) input.Mapper {
	return input.NewMapper(zoneRect(z), zoneRect(z))
}

type dirHarness struct {
	m       *Machine
	peer    *ctlPeer
	cap     *fakeCapture
	changes []Direction
}

func newDirHarness(zone capture.Zone, edge input.Edge) *dirHarness {
	h := &dirHarness{peer: &ctlPeer{}, cap: &fakeCapture{}}
	h.m = &Machine{
		Ctrl:     &Controller{Peer: h.peer, Des: ctlPeerID, Mapper: zoneMapper(zone)},
		Capture:  h.cap,
		Edge:     edge,
		Zone:     zone,
		OnChange: func(d Direction) { h.changes = append(h.changes, d) },
	}
	return h
}

func motion(dx, dy float32) ei.Event { return ei.Event{Kind: ei.Motion, DX: dx, DY: dy} }

func startEmulating(seq uint32) ei.Event {
	return ei.Event{Kind: ei.StartEmulating, Sequence: seq}
}

func button(code uint16, pressed bool) ei.Event {
	return ei.Event{Kind: ei.Button, Button: uint32(code), Pressed: pressed}
}

func (h *dirHarness) feed(t *testing.T, evs ...ei.Event) {
	t.Helper()
	for _, ev := range evs {
		if err := h.m.OnCaptureEvent(ev); err != nil {
			t.Fatalf("OnCaptureEvent(%v): %v", ev.Kind, err)
		}
	}
}

func (h *dirHarness) hideMice() int {
	n := 0
	for _, p := range h.peer.sent {
		if p.Type == protocol.HideMouse {
			n++
		}
	}
	return n
}

func (h *dirHarness) wantDir(t *testing.T, want Direction) {
	t.Helper()
	if got := h.m.Dir(); got != want {
		t.Fatalf("Dir() = %v, want %v", got, want)
	}
}

func (h *dirHarness) wantChanges(t *testing.T, want ...Direction) {
	t.Helper()
	if len(want) == 0 && len(h.changes) == 0 {
		return
	}
	if !reflect.DeepEqual(h.changes, want) {
		t.Fatalf("OnChange calls = %v, want %v", h.changes, want)
	}
}

func (h *dirHarness) wantOps(t *testing.T, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := h.cap.ops(); !reflect.DeepEqual(got, want) {
		t.Fatalf("capture calls = %v, want %v", got, want)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func wantRelease(t *testing.T, c capCall, id uint32, x, y float64) {
	t.Helper()
	if c.op != "release" || c.id != id || !near(c.x, x) || !near(c.y, y) {
		t.Fatalf("got %+v, want release(%d, %v, %v)", c, id, x, y)
	}
}

// pushTo drives the virtual cursor hard into the mirror edge, then once more
// so the return rule sees it pinned on two consecutive frames.
func pushTo(t *testing.T, h *dirHarness, dx, dy float32) {
	t.Helper()
	h.feed(t, motion(dx, dy))
	h.wantDir(t, DirHereRemote)
	h.feed(t, motion(dx, dy))
}

func TestDirectionString(t *testing.T) {
	for d, want := range map[Direction]string{
		DirLocal: "local", DirRemoteHere: "remote-here", DirHereRemote: "here-remote",
	} {
		if got := d.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int(d), got, want)
		}
	}
}

func TestActivatedEntersHereRemote(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 5000, 300)

	h.wantDir(t, DirHereRemote)
	h.wantChanges(t, DirHereRemote)
	h.wantOps(t)
	if len(h.peer.sent) != 1 {
		t.Fatalf("sent %d packets, want the entry move only", len(h.peer.sent))
	}
	p := h.peer.sent[0]
	wx, wy := zoneMapper(originZone).SwitchPoint(input.EdgeRight, 0, 300*65535/1080)
	if p.Type != protocol.Mouse || p.Mouse.DwFlags != protocol.WM_MOUSEMOVE ||
		p.Mouse.X != wx || p.Mouse.Y != wy || p.Des != ctlPeerID {
		t.Errorf("entry packet = %+v (des %d), want WM_MOUSEMOVE at (%d, %d) to %d",
			p.Mouse, p.Des, wx, wy, ctlPeerID)
	}
}

// TestActivatedNormalizesWithinOffsetZone: KWin reports the activation in
// global compositor coordinates, past the barrier by the crossing delta. Only
// the position relative to the zone means anything to the peer.
func TestActivatedNormalizesWithinOffsetZone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		x, y  float64
		wantY int32
	}{
		{"inside", 3920.1, 640, 540 * 65535 / 1080},
		{"above the zone", 3920.1, 50, 0},
		{"below the zone", 3920.1, 5000, 1079 * 65535 / 1080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDirHarness(offsetZone, input.EdgeRight)
			h.m.OnActivated(7, tc.x, tc.y)
			h.wantDir(t, DirHereRemote)
			wx, _ := zoneMapper(offsetZone).SwitchPoint(input.EdgeRight, 0, 0)
			p := h.peer.sent[0]
			if p.Mouse.X != wx || p.Mouse.Y != tc.wantY {
				t.Errorf("entry at (%d, %d), want (%d, %d)", p.Mouse.X, p.Mouse.Y, wx, tc.wantY)
			}
		})
	}
}

func TestMotionForwardsWhileHereRemote(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)
	h.feed(t, motion(10, 0), button(input.BTN_LEFT, true), button(input.BTN_LEFT, false))

	if len(h.peer.sent) != 4 {
		t.Fatalf("sent %d packets, want entry + move + down + up", len(h.peer.sent))
	}
	for i, p := range h.peer.sent {
		if p.Des != ctlPeerID {
			t.Errorf("packet %d addressed to %d, want %d", i, p.Des, ctlPeerID)
		}
	}
	if f := h.peer.sent[2].Mouse.DwFlags; f != protocol.WM_LBUTTONDOWN {
		t.Errorf("packet 2 flags 0x%X, want WM_LBUTTONDOWN", f)
	}
	h.wantDir(t, DirHereRemote)
	h.wantChanges(t, DirHereRemote)
}

func TestReturnRequiresPinnedTwice(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)

	// One big move reaches the peer's left edge: not a switch yet.
	h.feed(t, motion(-500, 0))
	if x, _ := h.m.Ctrl.Position(); x != 0 {
		t.Fatalf("cursor x = %d, want pinned at 0", x)
	}
	h.wantDir(t, DirHereRemote)

	// Still pinned, but moving along the edge rather than into it.
	h.feed(t, motion(0, 5))
	h.wantDir(t, DirHereRemote)
	h.wantOps(t)

	_, cy := h.m.Ctrl.Position()
	h.feed(t, motion(-1, 0))

	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirHereRemote, DirLocal)
	if last := h.peer.sent[len(h.peer.sent)-1]; last.Type != protocol.HideMouse {
		t.Errorf("last packet %v, want HideMouse", last.Type)
	}
	h.wantOps(t, "release")
	wantRelease(t, h.cap.calls[0], 1, 1918, float64(cy)*1080/65535)
}

// TestReturnReleasesForEachEdge checks the release point in global
// coordinates on a zone that does not start at the origin: 2 px inside the
// armed edge, the other axis carried over from the peer's cursor.
func TestReturnReleasesForEachEdge(t *testing.T) {
	z := offsetZone
	for _, tc := range []struct {
		edge   input.Edge
		ax, ay float64 // activation point, just past the edge
		dx, dy float32 // the push back towards us
		relX   func(cx, cy int32) float64
		relY   func(cx, cy int32) float64
	}{
		{input.EdgeRight, 3920.1, 640, -5000, 0,
			func(_, _ int32) float64 { return 3918 },
			func(_, cy int32) float64 { return 100 + float64(cy)*1080/65535 }},
		{input.EdgeLeft, 1999.9, 640, 5000, 0,
			func(_, _ int32) float64 { return 2002 },
			func(_, cy int32) float64 { return 100 + float64(cy)*1080/65535 }},
		{input.EdgeTop, 2960, 99.9, 0, 5000,
			func(cx, _ int32) float64 { return 2000 + float64(cx)*1920/65535 },
			func(_, _ int32) float64 { return 102 }},
		{input.EdgeBottom, 2960, 1180.1, 0, -5000,
			func(cx, _ int32) float64 { return 2000 + float64(cx)*1920/65535 },
			func(_, _ int32) float64 { return 1178 }},
	} {
		t.Run(tc.edge.String(), func(t *testing.T) {
			h := newDirHarness(z, tc.edge)
			h.m.OnActivated(4, tc.ax, tc.ay)
			h.wantDir(t, DirHereRemote)
			pushTo(t, h, tc.dx, tc.dy)
			h.wantDir(t, DirLocal)
			cx, cy := h.m.Ctrl.Position()
			h.wantOps(t, "release")
			wantRelease(t, h.cap.calls[0], 4, tc.relX(cx, cy), tc.relY(cx, cy))
		})
	}
}

func TestReturnIgnoresOtherEdges(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 540)
	for _, d := range [][2]float32{{0, -5000}, {0, 5000}, {5000, 0}} {
		for i := 0; i < 3; i++ {
			h.feed(t, motion(d[0], d[1]))
		}
		h.wantDir(t, DirHereRemote)
		// Back off the edge so the next one is reached cleanly.
		h.feed(t, motion(-d[0]/10, -d[1]/10))
	}
	h.wantOps(t)
	h.wantChanges(t, DirHereRemote)
}

// TestDisabledDoesNotRelease is scenario 2 with the backend disabling the
// session while we drive the peer: the capture is already over, so there is
// nothing to Release, but the session must be armed again, exactly once.
func TestDisabledDoesNotRelease(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)
	h.feed(t, ei.Event{Kind: ei.Key, Key: uint32(input.KEY_A), Pressed: true})
	h.m.OnDisabled()

	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirHereRemote, DirLocal)
	if h.hideMice() != 1 {
		t.Errorf("sent %d HideMouse, want 1", h.hideMice())
	}
	if last := h.peer.sent[len(h.peer.sent)-1]; last.Type != protocol.HideMouse {
		t.Errorf("last packet %v, want HideMouse after the key-up", last.Type)
	}
	if prev := h.peer.sent[len(h.peer.sent)-2]; prev.Type != protocol.Keyboard || prev.Keyboard.DwFlags&protocol.LLKHF_UP == 0 {
		t.Errorf("packet before HideMouse = %v flags %#x, want the held key's release", prev.Type, prev.Keyboard.DwFlags)
	}
	if r := h.cap.releases(); len(r) != 0 {
		t.Errorf("released %+v after Disabled; the capture is already over", r)
	}
	h.wantOps(t, "enable")
}

// TestDeactivatedReturnsWithoutEnable is scenario 2 as KWin 6.8 delivers
// Meta+Shift+Escape: StopEmulating, then Deactivated (not Disabled). The
// session stays enabled, so neither Release nor Enable is called, and the
// next crossing captures again.
func TestDeactivatedReturnsWithoutEnable(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.feed(t, startEmulating(1))
	h.m.OnActivated(1, 1925, 300)
	h.feed(t, ei.Event{Kind: ei.StopEmulating})
	h.m.OnDeactivated(1)

	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirHereRemote, DirLocal)
	if h.hideMice() != 1 {
		t.Errorf("sent %d HideMouse, want 1", h.hideMice())
	}
	h.wantOps(t)

	h.feed(t, startEmulating(2))
	h.m.OnActivated(2, 1925, 300)
	h.wantDir(t, DirHereRemote)
}

func TestPeerInputWhileHereRemoteHandsOver(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)
	h.feed(t, button(input.BTN_LEFT, true))
	_, cy := h.m.Ctrl.Position()
	before := len(h.peer.sent)

	h.m.OnPeerInput()

	h.wantDir(t, DirRemoteHere)
	h.wantChanges(t, DirHereRemote, DirRemoteHere)
	if h.hideMice() != 0 {
		t.Error("sent HideMouse on a Windows takeover; Windows already switched")
	}
	tail := h.peer.sent[before:]
	if len(tail) != 1 || tail[0].Mouse.DwFlags != protocol.WM_LBUTTONUP {
		t.Errorf("takeover sent %d packets, want the held button's release only", len(tail))
	}
	h.wantOps(t, "release")
	wantRelease(t, h.cap.calls[0], 1, 1918, float64(cy)*1080/65535)
}

// TestPeerInputWhileLocalKeepsBarrierArmed: the barrier stays armed while
// Windows drives us, so the person at this machine can still push through it.
// (KDE's portal ignores Disable anyway: it calls enable on KWin.)
func TestPeerInputWhileLocalKeepsBarrierArmed(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnPeerInput()

	h.wantDir(t, DirRemoteHere)
	h.wantChanges(t, DirRemoteHere)
	h.wantOps(t)
	if len(h.peer.sent) != 0 {
		t.Errorf("sent %d packets, want none", len(h.peer.sent))
	}

	h.m.OnPeerInput() // further input changes nothing
	h.wantOps(t)
	h.wantChanges(t, DirRemoteHere)
}

func TestSwitchedBackLeavesBarrierAlone(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnSwitchedBack() // not from RemoteHere: nothing to do
	h.wantOps(t)

	h.m.OnPeerInput()
	h.m.OnSwitchedBack()

	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirRemoteHere, DirLocal)
	h.wantOps(t)
}

func TestPeerLostWhileHereRemote(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)
	h.feed(t, button(input.BTN_LEFT, true))
	before := len(h.peer.sent)
	h.peer.failAt = h.peer.calls + 1 // the link is already dead

	h.m.OnPeerLost()

	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirHereRemote, DirLocal)
	tail := h.peer.sent[before:]
	if len(tail) != 2 || tail[0].Mouse.DwFlags != protocol.WM_LBUTTONUP || tail[1].Type != protocol.HideMouse {
		t.Errorf("peer-lost sends = %d packets, want button-up then HideMouse attempted", len(tail))
	}
	h.wantOps(t, "release", "disable")
	if h.cap.calls[0].id != 1 {
		t.Errorf("released activation %d, want 1", h.cap.calls[0].id)
	}
}

// TestPeerLostBeforeActivatedReleases is R12: KWin starts emulating before the
// portal's Activated reaches us. A teardown in that gap must still hand the
// pointer back, using the StartEmulating sequence as the activation id.
func TestPeerLostBeforeActivatedReleases(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.feed(t, startEmulating(5), motion(3, 0))
	h.m.OnPeerLost()

	h.wantDir(t, DirLocal)
	h.wantChanges(t)
	h.wantOps(t, "release", "disable")
	wantRelease(t, h.cap.calls[0], 5, 1918, 540)
	if len(h.peer.sent) != 0 {
		t.Errorf("sent %d packets, want none: we never entered", len(h.peer.sent))
	}
}

func TestPeerLostWhileLocalOnlyDisables(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnPeerLost()
	h.wantOps(t, "disable")
	h.wantChanges(t)

	h.m.OnPeerInput()
	h.m.OnPeerLost()
	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirRemoteHere, DirLocal)
}

func TestNilCaptureIsNoop(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.Capture = nil

	h.m.OnActivated(1, 1925, 300)
	h.wantDir(t, DirLocal)
	if err := h.m.OnCaptureEvent(motion(5, 0)); err != nil {
		t.Fatal(err)
	}
	h.m.OnDisabled()
	h.m.OnDeactivated(1)
	if len(h.peer.sent) != 0 {
		t.Errorf("sent %d packets with capture off", len(h.peer.sent))
	}

	h.m.OnPeerInput()
	h.wantDir(t, DirRemoteHere)
	h.m.OnSwitchedBack()
	h.wantDir(t, DirLocal)
	h.m.OnPeerInput()
	h.m.OnPeerLost()
	h.m.SetCaptureEnabled(false)
	h.m.SetCaptureEnabled(true)
	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirRemoteHere, DirLocal, DirRemoteHere, DirLocal)
}

func TestDisconnectedWhileHereRemote(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)

	err := h.m.OnCaptureEvent(ei.Event{Kind: ei.Disconnected})
	if !errors.Is(err, ErrCaptureDisconnected) {
		t.Fatalf("OnCaptureEvent(Disconnected) = %v, want ErrCaptureDisconnected", err)
	}
	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirHereRemote, DirLocal)
	if h.hideMice() != 1 {
		t.Errorf("sent %d HideMouse, want 1", h.hideMice())
	}
	h.wantOps(t, "release")
}

func TestDisconnectedWhileLocalStillSignals(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	err := h.m.OnCaptureEvent(ei.Event{Kind: ei.Disconnected})
	if !errors.Is(err, ErrCaptureDisconnected) {
		t.Fatalf("OnCaptureEvent(Disconnected) = %v, want ErrCaptureDisconnected", err)
	}
	h.wantOps(t)
	h.wantChanges(t)
}

// TestEventsBeforeActivatedAreReplayed is R8: on KWin 6.8 the first motion
// frames arrive before the portal's Activated. They are the start of the
// user's movement and must reach the peer, after the entry move.
func TestEventsBeforeActivatedAreReplayed(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.feed(t, startEmulating(9), motion(10, 0), ei.Event{Kind: ei.Frame}, motion(5, 2))
	if len(h.peer.sent) != 0 {
		t.Fatalf("sent %d packets before Activated, want none", len(h.peer.sent))
	}

	h.m.OnActivated(9, 1925, 300)

	ref, refPeer := newController()
	ref.Mapper = zoneMapper(originZone)
	mustNil(t, ref.Enter(input.EdgeRight, 0, 300*65535/1080))
	_, _ = ref.Motion(10, 0)
	_, _ = ref.Motion(5, 2)

	if len(h.peer.sent) != 3 {
		t.Fatalf("sent %d packets, want entry + 2 replayed moves", len(h.peer.sent))
	}
	for i := range refPeer.sent {
		if got, want := h.peer.sent[i].Mouse, refPeer.sent[i].Mouse; got != want {
			t.Errorf("packet %d = %+v, want %+v", i, got, want)
		}
	}
}

func TestStopEmulatingDropsBuffer(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.feed(t, startEmulating(9), motion(10, 0), ei.Event{Kind: ei.StopEmulating})
	h.m.OnActivated(9, 1925, 300)
	if len(h.peer.sent) != 1 {
		t.Errorf("sent %d packets, want the entry move only", len(h.peer.sent))
	}
}

func TestBufferIsBounded(t *testing.T) {
	for _, tc := range []struct {
		n, want int
	}{{256, 257}, {257, 1}} {
		h := newDirHarness(originZone, input.EdgeRight)
		h.feed(t, startEmulating(9))
		for i := 0; i < tc.n; i++ {
			h.feed(t, motion(0.1, 0))
		}
		h.m.OnActivated(9, 1925, 300)
		if len(h.peer.sent) != tc.want {
			t.Errorf("%d buffered events: sent %d packets, want %d", tc.n, len(h.peer.sent), tc.want)
		}
	}
}

func TestEventsInLocalWithoutStartAreDropped(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.feed(t, motion(10, 0), button(input.BTN_LEFT, true))
	h.m.OnActivated(1, 1925, 300)
	if len(h.peer.sent) != 1 {
		t.Errorf("sent %d packets, want the entry move only", len(h.peer.sent))
	}
}

func TestEventsWhileRemoteHereAreDropped(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnPeerInput()
	h.feed(t, startEmulating(3), motion(10, 0))
	if len(h.peer.sent) != 0 {
		t.Errorf("sent %d packets while Windows drives us", len(h.peer.sent))
	}
}

// TestActivatedWhileRemoteHereEnters: only this machine's own pointer can hit
// the barrier (the virtual mouse Windows drives is absolute, and KWin tests
// barriers on relative motion), so a barrier hit while Windows drives us is
// the person here taking over: cross to Windows.
func TestActivatedWhileRemoteHereEnters(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnPeerInput()
	h.m.OnActivated(3, 1925, 300)

	h.wantDir(t, DirHereRemote)
	h.wantChanges(t, DirRemoteHere, DirLocal, DirHereRemote)
	h.wantOps(t)
	if len(h.peer.sent) != 1 {
		t.Errorf("sent %d packets, want the entry move", len(h.peer.sent))
	}
}

func TestReactivationWhileHereRemoteLeavesFirst(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)
	h.feed(t, button(input.BTN_LEFT, true))
	before := len(h.peer.sent)

	h.m.OnActivated(2, 1925, 600)

	tail := h.peer.sent[before:]
	if len(tail) != 3 || tail[0].Mouse.DwFlags != protocol.WM_LBUTTONUP ||
		tail[1].Type != protocol.HideMouse || tail[2].Mouse.DwFlags != protocol.WM_MOUSEMOVE {
		t.Fatalf("re-activation sent %d packets, want button-up, HideMouse, entry move", len(tail))
	}
	h.wantChanges(t, DirHereRemote)

	h.m.OnDeactivated(1) // late, for the superseded capture
	h.wantDir(t, DirHereRemote)

	pushTo(t, h, -5000, 0)
	if r := h.cap.releases(); len(r) != 1 || r[0].id != 2 {
		t.Errorf("releases = %+v, want one for activation 2", r)
	}
}

func TestCaptureToggleOffWhileHereRemote(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)

	h.m.SetCaptureEnabled(false)
	h.wantDir(t, DirLocal)
	h.wantChanges(t, DirHereRemote, DirLocal)
	if h.hideMice() != 1 {
		t.Errorf("sent %d HideMouse, want 1", h.hideMice())
	}
	h.wantOps(t, "release", "disable")

	// The session is going away: a late activation must not drive the peer,
	// and must not leave KWin holding the pointer either.
	before := len(h.peer.sent)
	h.m.OnActivated(2, 1925, 300)
	h.feed(t, motion(5, 0))
	h.wantDir(t, DirLocal)
	if len(h.peer.sent) != before {
		t.Error("drove the peer after control_windows was turned off")
	}
	h.wantOps(t, "release", "disable", "release")
	wantRelease(t, h.cap.calls[2], 2, 1918, 300)

	// Turning it back on lifts the latch but leaves arming to the daemon,
	// which must place barriers and connect EIS before Enable.
	h.m.SetCaptureEnabled(true)
	h.wantOps(t, "release", "disable", "release")
	h.m.OnActivated(3, 1925, 300)
	h.wantDir(t, DirHereRemote)
}

func TestCaptureToggleOffBeforeActivatedReleases(t *testing.T) {
	h := newDirHarness(offsetZone, input.EdgeLeft)
	h.feed(t, startEmulating(6))
	h.m.SetCaptureEnabled(false)
	h.wantOps(t, "release", "disable")
	wantRelease(t, h.cap.calls[0], 6, 2002, 640)
}

// TestCaptureToggleOffKeepsRemoteHere: turning reverse control off does not
// change the fact that Windows is driving this machine.
func TestCaptureToggleOffKeepsRemoteHere(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnPeerInput()
	h.m.SetCaptureEnabled(false)
	h.wantDir(t, DirRemoteHere)
	h.wantChanges(t, DirRemoteHere)

	h.m.SetCaptureEnabled(true) // arming the new session is the daemon's job
	h.wantOps(t, "disable")
	h.m.OnSwitchedBack()
	h.wantOps(t, "disable")
}

// TestDisabledOutsideCaptureLeavesArmingAlone: the table re-enables only a
// capture the backend ended. Outside a capture, Local or RemoteHere, the
// daemon owns arming.
func TestDisabledOutsideCaptureLeavesArmingAlone(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnDisabled()
	h.wantOps(t)
	h.m.OnPeerInput()
	h.m.OnDisabled()
	h.wantOps(t)
	h.wantDir(t, DirRemoteHere)
}

func TestActivatedWithoutZoneReleases(t *testing.T) {
	h := newDirHarness(capture.Zone{}, input.EdgeRight)
	h.m.OnActivated(4, 1925, 300)
	h.wantDir(t, DirLocal)
	h.wantOps(t, "release")
	wantRelease(t, h.cap.calls[0], 4, 1925, 300)
	if len(h.peer.sent) != 0 {
		t.Errorf("sent %d packets with no zone", len(h.peer.sent))
	}
}

func TestHasFocusMeansRemoteHere(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	if h.m.HasFocus() {
		t.Error("HasFocus in Local")
	}
	h.m.OnActivated(1, 1925, 300)
	if h.m.HasFocus() {
		t.Error("HasFocus while driving the peer")
	}
	h.m.OnPeerInput()
	if !h.m.HasFocus() {
		t.Error("no HasFocus while the peer drives us")
	}
}

// handlerWithMachine builds a switchHarness handler whose direction machine
// drives a recording controller.
func handlerWithMachine(t *testing.T) (*Handler, *dirHarness, *MockInputDevice, *[]Direction) {
	t.Helper()
	hd, _, dev := switchHarness(t)
	dh := newDirHarness(originZone, input.EdgeRight)
	dh.m.OnChange = nil
	hd.SetMachine(dh.m)
	var dirs []Direction
	hd.OnDirection = func(d Direction) { dirs = append(dirs, d) }
	return hd, dh, dev, &dirs
}

// TestHandlerTakeoverFromHereRemote: the Windows user reached their own edge
// while we were driving. Windows has already switched, so no HideMouse; the
// pointer is released and capture disarmed before the packet is injected.
func TestHandlerTakeoverFromHereRemote(t *testing.T) {
	hd, dh, dev, dirs := handlerWithMachine(t)
	dh.m.OnActivated(1, 1925, 300)
	dh.feed(t, button(input.BTN_LEFT, true))

	hd.HandlePacket(mouseTo(4242, 2000, 30000))

	if got := hd.Machine().Dir(); got != DirRemoteHere {
		t.Fatalf("Dir() = %v, want remote-here", got)
	}
	if !reflect.DeepEqual(*dirs, []Direction{DirHereRemote, DirRemoteHere}) {
		t.Errorf("OnDirection calls = %v", *dirs)
	}
	if dh.hideMice() != 0 {
		t.Error("sent HideMouse on a Windows takeover")
	}
	dh.wantOps(t, "release")
	if len(dev.MouseMoves) != 1 {
		t.Errorf("injected %d moves, want the takeover packet", len(dev.MouseMoves))
	}
}

// TestHandlerDoesNotInjectWhileHereRemote: a peer packet the hand-back throttle
// keeps from counting as a takeover must not move our pointer while we are
// driving the peer.
func TestHandlerDoesNotInjectWhileHereRemote(t *testing.T) {
	hd, dh, dev, _ := handlerWithMachine(t)
	useClock(hd)
	enter(hd, 65432, 30000)
	push(hd, 2000, 1, 0) // hand back: lastSwitch is now
	if hd.Machine().Dir() != DirLocal {
		t.Fatalf("Dir() = %v after the hand-back, want local", hd.Machine().Dir())
	}
	dh.m.OnActivated(1, 1925, 300)
	moves := len(dev.MouseMoves)

	// A straggler inside the throttle window, addressed to us.
	hd.HandlePacket(mouseTo(4242, protocol.MoveMouseRelative+1, protocol.MoveMouseRelative))

	if hd.Machine().Dir() != DirHereRemote {
		t.Fatalf("Dir() = %v, want here-remote", hd.Machine().Dir())
	}
	if len(dev.MouseMoves) != moves {
		t.Error("injected a peer packet while driving the peer")
	}
}

// mouseTo builds a WM_MOUSEMOVE from the peer addressed to des.
func mouseTo(des uint32, x, y int32) *protocol.Packet {
	pkt := &protocol.Packet{Type: protocol.Mouse, Src: peerID, Des: des}
	pkt.Mouse.X, pkt.Mouse.Y = x, y
	pkt.Mouse.DwFlags = protocol.WM_MOUSEMOVE
	return pkt
}

// TestHandlerIgnoresMachineSwitchedWhileHereRemote: if Windows announces a
// switch while we are driving it (for instance on our own entry), control
// must not bounce straight back. Only a Mouse packet is a takeover.
func TestHandlerIgnoresMachineSwitchedWhileHereRemote(t *testing.T) {
	for _, des := range []uint32{4242, protocol.IDAll} {
		hd, dh, _, dirs := handlerWithMachine(t)
		dh.m.OnActivated(1, 1925, 300)
		sent := len(dh.peer.sent)

		hd.HandlePacket(machineSwitched(des))

		if got := hd.Machine().Dir(); got != DirHereRemote {
			t.Errorf("des %d: Dir() = %v, want here-remote", des, got)
		}
		if len(dh.peer.sent) != sent {
			t.Errorf("des %d: sent %d packets to the peer", des, len(dh.peer.sent)-sent)
		}
		dh.wantOps(t)
		if !reflect.DeepEqual(*dirs, []Direction{DirHereRemote}) {
			t.Errorf("des %d: OnDirection calls = %v", des, *dirs)
		}
	}
}

func TestHandlerDropsKeyboardWhileHereRemote(t *testing.T) {
	hd, dh, dev, _ := handlerWithMachine(t)
	dh.m.OnActivated(1, 1925, 300)

	pkt := &protocol.Packet{Type: protocol.Keyboard, Src: peerID, Des: 4242}
	pkt.Keyboard.WVk = 0x41
	hd.HandlePacket(pkt)

	if got := hd.Machine().Dir(); got != DirHereRemote {
		t.Errorf("Dir() = %v, want here-remote", got)
	}
	if len(dev.KeyDowns) != 0 {
		t.Error("injected a key while driving the peer")
	}
	dh.wantOps(t)
}

func TestHandlerIgnoresMouseForOtherMachinesWhileHereRemote(t *testing.T) {
	hd, dh, dev, _ := handlerWithMachine(t)
	dh.m.OnActivated(1, 1925, 300)

	hd.HandlePacket(mouseTo(9999, 2000, 30000))

	if got := hd.Machine().Dir(); got != DirHereRemote {
		t.Errorf("Dir() = %v, want here-remote", got)
	}
	if len(dev.MouseMoves) != 0 {
		t.Error("injected a packet addressed to another machine")
	}
	dh.wantOps(t)
}

// TestForcedReleaseRefusesInFlightActivation: a forced exit releases the
// capture KWin started (R12), but the portal's Activated for it lags behind
// ei by a few frames. When it lands it must be released again, not entered.
func TestForcedReleaseRefusesInFlightActivation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		force func(*dirHarness)
		rearm func(*dirHarness)
	}{
		{"peer lost", func(h *dirHarness) { h.m.OnPeerLost() }, func(*dirHarness) {}},
		{"disconnected", func(h *dirHarness) {
			_ = h.m.OnCaptureEvent(ei.Event{Kind: ei.Disconnected})
		}, func(*dirHarness) {}},
		{"control_windows off", func(h *dirHarness) { h.m.SetCaptureEnabled(false) },
			func(h *dirHarness) { h.m.SetCaptureEnabled(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDirHarness(originZone, input.EdgeRight)
			h.feed(t, startEmulating(5), motion(3, 0))
			tc.force(h)
			h.m.OnActivated(5, 1925, 300)

			h.wantDir(t, DirLocal)
			h.wantChanges(t)
			if len(h.peer.sent) != 0 {
				t.Fatalf("sent %d packets for a released capture", len(h.peer.sent))
			}
			r := h.cap.releases()
			if len(r) != 2 {
				t.Fatalf("releases = %+v, want the forced one and the late activation's", r)
			}
			wantRelease(t, r[1], 5, 1918, 300)

			// A fresh capture afterwards still works.
			tc.rearm(h)
			h.feed(t, startEmulating(6))
			h.m.OnActivated(6, 1925, 300)
			h.wantDir(t, DirHereRemote)
			if len(h.peer.sent) != 1 {
				t.Errorf("sent %d packets, want the entry move", len(h.peer.sent))
			}
		})
	}
}

// TestActivationAfterPeerLossNeedsAFreshCapture: after a lost peer or a dead
// ei connection, an Activated with no StartEmulating behind it belongs to the
// old session and is released. A new emulation or OnArmed re-opens the gate.
func TestActivationAfterPeerLossNeedsAFreshCapture(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnPeerLost()
	h.m.OnActivated(3, 1925, 300)
	h.wantDir(t, DirLocal)
	h.wantOps(t, "disable", "release")

	h.m.OnArmed()
	h.m.OnActivated(4, 1925, 300)
	h.wantDir(t, DirHereRemote)
}

func TestActivatedWithoutPeerIsReleased(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.Ctrl.Peer = nil
	h.m.OnActivated(4, 1925, 300)
	h.wantDir(t, DirLocal)
	h.wantOps(t, "release")
	wantRelease(t, h.cap.calls[0], 4, 1918, 300)
}

// TestStaleDeactivatedKeepsNewCapture: the user comes home and crosses again
// quickly. ei delivers the new capture's start and motion before the portal
// delivers the old capture's Deactivated, which must not wipe them.
func TestStaleDeactivatedKeepsNewCapture(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)
	pushTo(t, h, -5000, 0)
	h.wantDir(t, DirLocal)

	h.feed(t, startEmulating(2), motion(10, 0), motion(5, 0))
	h.m.OnDeactivated(1)
	before := len(h.peer.sent)
	h.m.OnActivated(2, 1925, 300)

	tail := h.peer.sent[before:]
	if len(tail) != 3 {
		t.Fatalf("sent %d packets, want entry + 2 replayed moves", len(tail))
	}
	if tail[1].Mouse.X <= tail[0].Mouse.X || tail[2].Mouse.X <= tail[1].Mouse.X {
		t.Errorf("replayed moves do not continue from the entry: %d, %d, %d",
			tail[0].Mouse.X, tail[1].Mouse.X, tail[2].Mouse.X)
	}
}

// TestStaleDeactivatedIgnoredWhileHereRemote: a Deactivated for a capture we
// already released does not end the current one, but an unknown id still
// does: the escape hatch must always work.
func TestStaleDeactivatedIgnoredWhileHereRemote(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnActivated(1, 1925, 300)
	pushTo(t, h, -5000, 0)
	h.feed(t, startEmulating(2))
	h.m.OnActivated(2, 1925, 300)
	hidden := h.hideMice()

	h.m.OnDeactivated(1)
	h.wantDir(t, DirHereRemote)
	if h.hideMice() != hidden {
		t.Error("a stale Deactivated closed the current capture")
	}

	h.m.OnDeactivated(77)
	h.wantDir(t, DirLocal)
}

// seqCapture and seqMouse write capture calls and injected moves into one
// log, so a test can check the order across the two.
type seqCapture struct {
	inner CaptureControl
	log   *[]string
}

func (s seqCapture) Enable() error {
	*s.log = append(*s.log, "enable")
	return s.inner.Enable()
}

func (s seqCapture) Disable() error {
	*s.log = append(*s.log, "disable")
	return s.inner.Disable()
}

func (s seqCapture) Release(id uint32, x, y float64) error {
	*s.log = append(*s.log, "release")
	return s.inner.Release(id, x, y)
}

type seqMouse struct {
	MouseDevice
	log *[]string
}

func (s seqMouse) MoveTo(x, y int32) error {
	*s.log = append(*s.log, fmt.Sprintf("move(%d,%d)", x, y))
	return s.MouseDevice.MoveTo(x, y)
}

// TestWindowsTakeoverMapsEntryPoint is scenario 4: the Windows user reached
// their own edge while we drove them, and Windows' first Mouse packet to us
// carries the point it chose. OnPeerInput has no coordinates, so the capture
// is released at our own return point; the packet, injected right after, then
// puts the pointer where Windows chose. Windows has already switched, so its
// cursor must stay visible: no HideMouse.
func TestWindowsTakeoverMapsEntryPoint(t *testing.T) {
	hd, dh, dev, dirs := handlerWithMachine(t)
	var seq []string
	dh.m.Capture = seqCapture{inner: dh.cap, log: &seq}
	hd.Mouse = seqMouse{MouseDevice: dev, log: &seq}
	dh.m.OnActivated(1, 1925, 300)
	dh.feed(t, motion(-40, 25))
	_, cy := dh.m.Ctrl.Position()

	const px, py = 1200, 41000 // where Windows put our pointer, normalized
	hd.HandlePacket(mouseTo(4242, px, py))

	wx, wy := hd.currentMapper().MapAbsolute(px, py)
	want := []string{"release", fmt.Sprintf("move(%d,%d)", wx, wy)}
	if !reflect.DeepEqual(seq, want) {
		t.Fatalf("calls = %v, want %v", seq, want)
	}
	wantRelease(t, dh.cap.calls[0], 1, 1918, float64(cy)*1080/65535)
	if dh.hideMice() != 0 {
		t.Error("sent HideMouse on a Windows takeover")
	}
	if got := hd.Machine().Dir(); got != DirRemoteHere {
		t.Errorf("Dir() = %v, want remote-here", got)
	}
	if !reflect.DeepEqual(*dirs, []Direction{DirHereRemote, DirRemoteHere}) {
		t.Errorf("OnDirection calls = %v", *dirs)
	}
}

// TestActivationWithHeldButtonIsNotReplayed is scenario 5. KWin 6.7.x can
// activate the barrier mid-drag, so the press happened before the capture and
// ei only ever shows its release. The release is forwarded (Windows tolerates
// an unmatched up) and no press is made up for it; anything Windows did see
// pressed is released on the way home.
func TestActivationWithHeldButtonIsNotReplayed(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, h *dirHarness)
	}{
		{"up after Activated", func(t *testing.T, h *dirHarness) {
			h.feed(t, startEmulating(1))
			h.m.OnActivated(1, 1925, 300)
			h.feed(t, button(input.BTN_LEFT, false))
		}},
		{"up buffered before Activated", func(t *testing.T, h *dirHarness) {
			h.feed(t, startEmulating(1), button(input.BTN_LEFT, false))
			h.m.OnActivated(1, 1925, 300)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDirHarness(originZone, input.EdgeRight)
			tc.run(t, h)
			h.wantDir(t, DirHereRemote)
			if len(h.peer.sent) != 2 || h.peer.sent[0].Mouse.DwFlags != protocol.WM_MOUSEMOVE ||
				h.peer.sent[1].Mouse.DwFlags != protocol.WM_LBUTTONUP {
				t.Fatalf("sent %d packets, want the entry move then the unmatched up", len(h.peer.sent))
			}

			h.feed(t, button(input.BTN_RIGHT, true))
			pushTo(t, h, -5000, 0)
			h.wantDir(t, DirLocal)
			n := len(h.peer.sent)
			if h.peer.sent[n-2].Mouse.DwFlags != protocol.WM_RBUTTONUP || h.peer.sent[n-1].Type != protocol.HideMouse {
				t.Errorf("return ended with flags %#x then %v, want the right button's up then HideMouse",
					h.peer.sent[n-2].Mouse.DwFlags, h.peer.sent[n-1].Type)
			}
			for i, p := range h.peer.sent {
				if p.Type == protocol.Mouse && p.Mouse.DwFlags == protocol.WM_LBUTTONDOWN {
					t.Errorf("packet %d is a synthesized left press", i)
				}
			}
		})
	}
}

// TestActivationPositionClamped is scenario 6: KWin reports the activation
// position plus the crossing delta, so it can lie far outside the zone. The
// entry point comes from the position clamped into the zone: never negative,
// never beyond it.
func TestActivationPositionClamped(t *testing.T) {
	for _, tc := range []struct {
		name  string
		x, y  float64
		wantY int32
	}{
		{"far right, above", 9000, -50, 0},
		{"far right, below", 9000, 5000, 1079 * 65535 / 1080},
		{"far left, far above", -9000, -9000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDirHarness(originZone, input.EdgeRight)
			h.m.OnActivated(1, tc.x, tc.y)
			h.wantDir(t, DirHereRemote)

			p := h.peer.sent[0]
			wx, _ := zoneMapper(originZone).SwitchPoint(input.EdgeRight, 0, tc.wantY)
			if p.Mouse.X != wx || p.Mouse.Y != tc.wantY {
				t.Errorf("entry at (%d, %d), want (%d, %d)", p.Mouse.X, p.Mouse.Y, wx, tc.wantY)
			}
			if p.Mouse.Y < 0 || p.Mouse.Y > absMax || p.Mouse.X < 0 || p.Mouse.X > absMax {
				t.Errorf("entry (%d, %d) outside 0..%d", p.Mouse.X, p.Mouse.Y, absMax)
			}
		})
	}
}

// recordLogs routes slog to a recorder for the rest of the test.
func recordLogs(t *testing.T) *logRecorder {
	t.Helper()
	r := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(r))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return r
}

// logRecorder keeps the messages logged at Info or above.
type logRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *logRecorder) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, rec.Message)
	return nil
}

func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *logRecorder) WithGroup(string) slog.Handler      { return r }

func (r *logRecorder) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

func nextMachineFrom(src uint32) *protocol.Packet {
	pkt := &protocol.Packet{Type: protocol.NextMachine, Src: src, Des: 4242}
	pkt.Mouse.WheelDelta = int32(4242)
	return pkt
}

// TestNextMachineFromPeerLogsOnce is scenario 10: with "Move mouse relatively"
// on, the Windows machine we drive asks us to switch (NextMachine) instead of
// switching itself. Out of scope for v1: one Info line per connection with a
// hint, the direction left alone, nothing sent back.
func TestNextMachineFromPeerLogsOnce(t *testing.T) {
	hd, dh, dev, dirs := handlerWithMachine(t)
	logs := recordLogs(t)
	dh.m.OnActivated(1, 1925, 300)
	sent := len(dh.peer.sent)

	hd.HandlePacket(nextMachineFrom(peerID))
	hd.HandlePacket(nextMachineFrom(peerID))

	lines := logs.lines()
	if len(lines) != 1 || !strings.Contains(lines[0], "relatively") {
		t.Fatalf("logged %q, want one line with the relative-mode hint", lines)
	}
	if got := hd.Machine().Dir(); got != DirHereRemote {
		t.Errorf("Dir() = %v, want here-remote", got)
	}
	if !reflect.DeepEqual(*dirs, []Direction{DirHereRemote}) {
		t.Errorf("OnDirection calls = %v", *dirs)
	}
	if len(dh.peer.sent) != sent || len(dev.MouseMoves) != 0 {
		t.Errorf("acted on NextMachine: %d packets sent, %d moves injected", len(dh.peer.sent)-sent, len(dev.MouseMoves))
	}
	dh.wantOps(t)

	// A new connection logs it again.
	hd.peerLost()
	hd.HandlePacket(nextMachineFrom(peerID))
	if n := len(logs.lines()); n != 2 {
		t.Errorf("logged %d lines after a reconnect, want 2", n)
	}
}

// hideMouse builds the HideMouse the peer sends the machine it stops driving.
func hideMouse(des uint32) *protocol.Packet {
	return &protocol.Packet{Type: protocol.HideMouse, Src: peerID, Des: des}
}

// peerKey builds a key packet from the peer addressed to us.
func peerKey(vk int32, up bool) *protocol.Packet {
	pkt := &protocol.Packet{Type: protocol.Keyboard, Src: peerID, Des: 4242}
	pkt.Keyboard.WVk = vk
	if up {
		pkt.Keyboard.DwFlags = protocol.LLKHF_UP
	}
	return pkt
}

// TestHandlerHideMouseEndsRemoteHere: in MWB's default absolute mode Windows
// decides the switch back itself and tells the machine it leaves only with
// HideMouse. That is the hand-back: go Local, re-arm the barrier once, and
// release whatever the peer left held in our injector.
func TestHandlerHideMouseEndsRemoteHere(t *testing.T) {
	for _, des := range []uint32{4242, protocol.IDAll} {
		hd, dh, dev, dirs := handlerWithMachine(t)
		hd.HandlePacket(mouseTo(4242, 2000, 30000)) // absolute: Windows drives us
		if got := hd.Machine().Dir(); got != DirRemoteHere {
			t.Fatalf("des %d: Dir() = %v after the peer's packet, want remote-here", des, got)
		}
		hd.HandlePacket(peerKey(0x41, false)) // A held
		down := mouseTo(4242, 2000, 30000)
		down.Mouse.DwFlags = protocol.WM_LBUTTONDOWN
		hd.HandlePacket(down)

		hd.HandlePacket(hideMouse(des))

		if got := hd.Machine().Dir(); got != DirLocal {
			t.Fatalf("des %d: Dir() = %v after HideMouse, want local", des, got)
		}
		dh.wantOps(t)
		if !reflect.DeepEqual(*dirs, []Direction{DirRemoteHere, DirLocal}) {
			t.Errorf("des %d: OnDirection calls = %v", des, *dirs)
		}
		keyA, _ := input.VKToKeyCode(0x41)
		if !reflect.DeepEqual(dev.KeyUps, []uint16{keyA}) {
			t.Errorf("des %d: key-ups = %v, want [%d]", des, dev.KeyUps, keyA)
		}
		if !reflect.DeepEqual(dev.ButtonUps, []uint16{input.BTN_LEFT}) {
			t.Errorf("des %d: button-ups = %v, want [BTN_LEFT]", des, dev.ButtonUps)
		}
		if len(dh.peer.sent) != 0 {
			t.Errorf("des %d: sent %d packets to the peer", des, len(dh.peer.sent))
		}
	}
}

// TestHandlerReleasesOnlyStillHeldOnHideMouse: a key or button the peer
// already released is not released a second time.
func TestHandlerReleasesOnlyStillHeldOnHideMouse(t *testing.T) {
	hd, _, dev, _ := handlerWithMachine(t)
	hd.HandlePacket(mouseTo(4242, 2000, 30000))
	hd.HandlePacket(peerKey(0x41, false))
	hd.HandlePacket(peerKey(0x41, true))
	ups := len(dev.KeyUps)

	hd.HandlePacket(hideMouse(4242))

	if len(dev.KeyUps) != ups {
		t.Errorf("key-ups = %v, want no extra release", dev.KeyUps)
	}
}

// TestHandlerHideMouseForAnotherMachineIgnored: a HideMouse addressed to a
// third machine says nothing about us.
func TestHandlerHideMouseForAnotherMachineIgnored(t *testing.T) {
	hd, dh, dev, _ := handlerWithMachine(t)
	hd.HandlePacket(mouseTo(4242, 2000, 30000))
	hd.HandlePacket(peerKey(0x41, false))

	hd.HandlePacket(hideMouse(9999))

	if got := hd.Machine().Dir(); got != DirRemoteHere {
		t.Errorf("Dir() = %v, want remote-here", got)
	}
	dh.wantOps(t)
	if len(dev.KeyUps) != 0 {
		t.Errorf("released keys %v on someone else's HideMouse", dev.KeyUps)
	}
}

// TestHandlerHideMouseOutsideRemoteHereIgnored: while we drive the peer, or
// while each machine drives itself, HideMouse changes nothing.
func TestHandlerHideMouseOutsideRemoteHereIgnored(t *testing.T) {
	t.Run("here-remote", func(t *testing.T) {
		hd, dh, _, dirs := handlerWithMachine(t)
		dh.m.OnActivated(1, 1925, 300)
		sent := len(dh.peer.sent)

		hd.HandlePacket(hideMouse(4242))

		if got := hd.Machine().Dir(); got != DirHereRemote {
			t.Errorf("Dir() = %v, want here-remote", got)
		}
		dh.wantOps(t)
		if len(dh.peer.sent) != sent {
			t.Errorf("sent %d packets", len(dh.peer.sent)-sent)
		}
		if !reflect.DeepEqual(*dirs, []Direction{DirHereRemote}) {
			t.Errorf("OnDirection calls = %v", *dirs)
		}
	})
	t.Run("local", func(t *testing.T) {
		hd, dh, _, dirs := handlerWithMachine(t)
		hd.HandlePacket(hideMouse(4242))
		if got := hd.Machine().Dir(); got != DirLocal {
			t.Errorf("Dir() = %v, want local", got)
		}
		dh.wantOps(t)
		if len(*dirs) != 0 {
			t.Errorf("OnDirection calls = %v", *dirs)
		}
	})
}

// TestStalledPeerReleasesThePointer: the peer vanishes while we drive it.
// Motion fills the socket and the send blocks inside the handler's lock;
// the write deadline must break it, close the connection, and let the
// receive loop's peer-lost path give the pointer back.
func TestStalledPeerReleasesThePointer(t *testing.T) {
	withSendTimeout(t, 50*time.Millisecond)
	conn, theirs := pipeConn(t)

	hd := &Handler{Mouse: &MockInputDevice{}, Keyboard: &MockInputDevice{}}
	fc := &fakeCapture{}
	m := &Machine{
		Ctrl:    &Controller{Peer: conn, Des: ctlPeerID, Mapper: zoneMapper(originZone)},
		Capture: fc,
		Edge:    input.EdgeRight,
		Zone:    originZone,
	}
	hd.SetMachine(m)

	// The peer reads our entry move, then stops reading for good.
	entered := make(chan struct{})
	go func() {
		_, _ = io.ReadFull(theirs, make([]byte, protocol.PacketSize))
		close(entered)
	}()
	loop := make(chan error, 1)
	go func() { loop <- ReceiveLoop(conn, hd) }()

	hd.Do(func() { m.OnActivated(1, 1925, 300) })
	<-entered
	hd.Do(func() {
		if m.Dir() != DirHereRemote {
			t.Errorf("Dir() = %v after the entry, want here-remote", m.Dir())
		}
	})

	sent := make(chan struct{})
	go func() {
		hd.Do(func() { _ = m.OnCaptureEvent(motion(5, 0)) }) // wedges, then times out
		close(sent)
	}()
	select {
	case <-loop:
	case <-time.After(5 * time.Second):
		t.Fatal("the receive loop never ended after the send wedged")
	}
	<-sent

	hd.Do(func() {
		if m.Dir() != DirLocal {
			t.Errorf("Dir() = %v, want local after the peer was lost", m.Dir())
		}
		if r := fc.releases(); len(r) != 1 || r[0].id != 1 {
			t.Errorf("releases = %+v, want the capture released once", r)
		}
	})
}

// TestLeavingHereRemoteCancelsKeyRepeat: whatever ends our control of the
// peer, the key we were holding stops repeating there.
func TestLeavingHereRemoteCancelsKeyRepeat(t *testing.T) {
	for name, exit := range map[string]func(*dirHarness){
		"takeover":    func(h *dirHarness) { h.m.OnPeerInput() },
		"peer lost":   func(h *dirHarness) { h.m.OnPeerLost() },
		"deactivated": func(h *dirHarness) { h.m.OnDeactivated(1) },
		"disabled":    func(h *dirHarness) { h.m.OnDisabled() },
	} {
		h := newDirHarness(originZone, input.EdgeRight)
		clk := &fakeRepeatClock{}
		h.m.Ctrl.Do = func(f func()) { f() }
		h.m.Ctrl.afterFunc = clk.after
		h.m.OnActivated(1, 1925, 300)
		h.feed(t, ei.Event{Kind: ei.Key, Key: uint32(input.KEY_A), Pressed: true})
		if len(clk.live()) != 1 {
			t.Fatalf("%s: holding A scheduled %d repeats", name, len(clk.live()))
		}
		exit(h)
		if h.m.Dir() == DirHereRemote {
			t.Fatalf("%s: still here-remote", name)
		}
		if len(clk.live()) != 0 {
			t.Errorf("%s: %d live repeat timers after leaving here-remote", name, len(clk.live()))
		}
	}
}

// Live (KWin 6.8.2 + PowerToys): right after this machine hands control back
// from Windows, Windows broadcasts MachineSwitched announcing that this
// machine is active again. It is not Windows taking over: with reverse
// control on, only input addressed to us proves the peer drives us.
func TestHandlerIgnoresMachineSwitchedAfterHandBack(t *testing.T) {
	for _, des := range []uint32{4242, protocol.IDAll} {
		hd, dh, _, _ := handlerWithMachine(t)
		dh.m.OnActivated(1, 1925, 300)
		dh.m.OnDeactivated(1) // back home
		dh.cap.calls = nil

		hd.HandlePacket(machineSwitched(des))

		if got := hd.Machine().Dir(); got != DirLocal {
			t.Errorf("des %d: Dir() = %v, want local", des, got)
		}
		dh.wantOps(t) // the barrier stays armed

		hd.HandlePacket(mouseTo(4242, 2000, 30000))
		if got := hd.Machine().Dir(); got != DirRemoteHere {
			t.Errorf("des %d: after a Mouse packet Dir() = %v, want remote-here", des, got)
		}
	}
}

// TestLocalCaptureWhilePeerDrivesUsTakesOver is the live bug: Windows drove
// this machine, the person here picked up this machine's mouse and pushed it
// through the edge. That must cross to Windows, not release the capture: KDE's
// portal refuses a Release that comes before its Activated ("Session is not
// activated"), which left KWin holding the pointer until Meta+Shift+Escape.
func TestLocalCaptureWhilePeerDrivesUsTakesOver(t *testing.T) {
	h := newDirHarness(originZone, input.EdgeRight)
	h.m.OnPeerInput()
	h.cap.calls = nil

	h.feed(t, startEmulating(9), motion(5, 0))
	h.wantDir(t, DirLocal)
	h.wantOps(t)

	h.m.OnActivated(9, 1925, 300)
	h.wantDir(t, DirHereRemote)
	h.wantChanges(t, DirRemoteHere, DirLocal, DirHereRemote)
	h.wantOps(t)
	if len(h.peer.sent) != 2 {
		t.Errorf("sent %d packets, want the entry move and the buffered motion", len(h.peer.sent))
	}
}
