package capture

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

func recv(t *testing.T, s Session) Signal {
	t.Helper()
	select {
	case sig, ok := <-s.Signals():
		if !ok {
			t.Fatal("Signals closed while waiting for a signal")
		}
		return sig
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a signal")
	}
	return Signal{}
}

func requireClosed(t *testing.T, s Session) {
	t.Helper()
	select {
	case sig, ok := <-s.Signals():
		if ok {
			t.Fatalf("unexpected signal %+v", sig)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Signals not closed")
	}
}

func TestOpenV2SendsRestoreToken(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{RestoreToken: "abc"})

	if got := s.RestoreToken(); got != "fresh-token" {
		t.Errorf("RestoreToken() = %q, want the token the portal replied with", got)
	}
	if got := s.Version(); got != 2 {
		t.Errorf("Version() = %d, want 2", got)
	}
	if got := r.f.callOrder(); !reflect.DeepEqual(got, []string{"CreateSession2", "Start"}) {
		t.Fatalf("calls = %v, want CreateSession2 then Start", got)
	}

	opts := get(r.f, func(f *fakePortal) map[string]dbus.Variant { return f.startOpts })
	if v, _ := opts["persist_mode"].Value().(uint32); v != 2 {
		t.Errorf("persist_mode = %v, want uint32 2", opts["persist_mode"])
	}
	if v, _ := opts["capabilities"].Value().(uint32); v != 3 {
		t.Errorf("capabilities = %v, want uint32 3", opts["capabilities"])
	}
	if v, _ := opts["restore_token"].Value().(string); v != "abc" {
		t.Errorf("restore_token = %v, want abc", opts["restore_token"])
	}
}

func TestOpenOmitsEmptyRestoreToken(t *testing.T) {
	r := newRig(t, 2)
	r.open(t, Options{})
	if _, ok := get(r.f, func(f *fakePortal) map[string]dbus.Variant { return f.startOpts })["restore_token"]; ok {
		t.Error("restore_token sent although none was stored")
	}
}

func TestOpenV1FallsBackToCreateSession(t *testing.T) {
	r := newRig(t, 1)
	s := r.open(t, Options{RestoreToken: "ignored"})

	if got := r.f.callOrder(); !reflect.DeepEqual(got, []string{"CreateSession"}) {
		t.Fatalf("calls = %v, want only CreateSession", got)
	}
	if s.RestoreToken() != "" {
		t.Errorf("RestoreToken() = %q, want empty on a version 1 portal", s.RestoreToken())
	}
	if got := s.Version(); got != 1 {
		t.Errorf("Version() = %d, want 1", got)
	}
	create := get(r.f, func(f *fakePortal) map[string]dbus.Variant { return f.createOpts })
	if v, _ := create["capabilities"].Value().(uint32); v != 3 {
		t.Errorf("capabilities = %v, want uint32 3", create["capabilities"])
	}
}

func TestConsentDeniedMapsToError(t *testing.T) {
	r := newRig(t, 2)
	r.f.set(func(f *fakePortal) { f.responseCode = 1 })
	_, err := Open(ctxT(t), r.client, Options{})
	if !errors.Is(err, ErrConsentDenied) {
		t.Fatalf("err = %v, want ErrConsentDenied", err)
	}
	// The half-open session must not be left behind in the portal.
	if n := get(r.f, func(f *fakePortal) int { return f.sessionCloses }); n != 1 {
		t.Errorf("Session.Close called %d times after denial, want 1", n)
	}
}

func TestRequestEndedByPortalIsAnError(t *testing.T) {
	r := newRig(t, 2)
	r.f.set(func(f *fakePortal) { f.responseCode = 2 })
	_, err := Open(ctxT(t), r.client, Options{})
	if err == nil || errors.Is(err, ErrConsentDenied) {
		t.Fatalf("err = %v, want a generic failure", err)
	}
}

func TestTokensAreUniqueAndNeverPlaceholders(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	ctx := ctxT(t)
	for i := 0; i < 3; i++ {
		if _, _, err := s.Zones(ctx); err != nil {
			t.Fatal(err)
		}
	}

	seen := map[string]bool{}
	handleTokens := get(r.f, func(f *fakePortal) []string { return append([]string{}, f.handleTokens...) })
	sessionTokens := get(r.f, func(f *fakePortal) []string { return append([]string{}, f.sessionTokens...) })
	all := append(append([]string{}, handleTokens...), sessionTokens...)
	if len(handleTokens) != 4 || len(sessionTokens) != 1 {
		t.Fatalf("recorded %d handle and %d session tokens, want 4 and 1",
			len(handleTokens), len(sessionTokens))
	}
	for _, tok := range all {
		if !strings.HasPrefix(tok, "plasma_mwb_") || len(tok) < len("plasma_mwb_1_")+16 {
			t.Errorf("token %q looks like a placeholder", tok)
		}
		if seen[tok] {
			t.Errorf("token %q reused", tok)
		}
		seen[tok] = true
	}
}

func TestZones(t *testing.T) {
	r := newRig(t, 2)
	r.f.set(func(f *fakePortal) { f.zones, f.zoneSet = []Zone{zoneA, zoneB}, 42 })
	s := r.open(t, Options{})

	zones, set, err := s.Zones(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if set != 42 || !reflect.DeepEqual(zones, []Zone{zoneA, zoneB}) {
		t.Fatalf("Zones() = %+v, %d", zones, set)
	}
}

func TestSetBarriersUsesUnderscoreKey(t *testing.T) {
	r := newRig(t, 2)
	r.f.set(func(f *fakePortal) { f.failedBarriers = []uint32{2} })
	s := r.open(t, Options{})

	failed, err := s.SetBarriers(ctxT(t), 9,
		Barrier{ID: 1, X1: 1920, Y1: 0, X2: 1920, Y2: 1079},
		Barrier{ID: 2, X1: 5, Y1: 6, X2: 7, Y2: 6})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(failed, []uint32{2}) {
		t.Errorf("failed = %v, want [2]", failed)
	}

	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if r.f.barrierZoneSet != 9 {
		t.Errorf("zone_set = %d, want 9", r.f.barrierZoneSet)
	}
	if len(r.f.barriers) != 2 {
		t.Fatalf("got %d barriers, want 2", len(r.f.barriers))
	}
	b := r.f.barriers[0]
	if len(b) != 2 {
		t.Errorf("barrier keys = %v, want exactly barrier_id and position", b)
	}
	if got := b["barrier_id"].Signature().String(); got != "u" {
		t.Errorf("barrier_id signature = %q, want u", got)
	}
	if got := b["barrier_id"].Value(); got != uint32(1) {
		t.Errorf("barrier_id = %v, want 1", got)
	}
	want := []any{int32(1920), int32(0), int32(1920), int32(1079)}
	if got := b["position"].Value(); !reflect.DeepEqual(got, want) {
		t.Errorf("position = %v, want %v", got, want)
	}
}

func TestSetBarriersWireSignature(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	if _, err := s.SetBarriers(ctxT(t), 9, Barrier{ID: 1, X1: 1920, Y1: 0, X2: 1920, Y2: 1079}); err != nil {
		t.Fatal(err)
	}

	msg := r.mon.call(t, "SetPointerBarriers")
	if got := msg.Headers[dbus.FieldSignature].Value().(dbus.Signature).String(); got != "oa{sv}aa{sv}u" {
		t.Errorf("body signature = %s, want oa{sv}aa{sv}u", got)
	}
	barriers, ok := msg.Body[2].([]map[string]dbus.Variant)
	if !ok || len(barriers) != 1 {
		t.Fatalf("barriers on the wire: %#v", msg.Body[2])
	}
	if got := barriers[0]["position"].Signature().String(); got != "(iiii)" {
		t.Errorf("position signature = %q, want (iiii)", got)
	}
	if got := barriers[0]["barrier_id"].Signature().String(); got != "u" {
		t.Errorf("barrier_id signature = %q, want u", got)
	}
}

func TestSetBarriersWithNoneClearsThem(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	if _, err := s.SetBarriers(ctxT(t), 1); err != nil {
		t.Fatal(err)
	}
	n := get(r.f, func(f *fakePortal) int { return len(f.barriers) })
	if r.f.called("SetPointerBarriers") != 1 || n != 0 {
		t.Errorf("empty SetBarriers sent %d barriers", n)
	}
}

func TestSetBarriersRejectsZeroID(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	if _, err := s.SetBarriers(ctxT(t), 1, Barrier{ID: 0}); err == nil {
		t.Fatal("barrier id 0 accepted")
	}
	if r.f.called("SetPointerBarriers") != 0 {
		t.Error("the portal was called with an invalid barrier")
	}
}

func TestSignalsAreDelivered(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	h := r.f.sessionHandle()

	r.f.emit(t, h, "Activated", map[string]dbus.Variant{
		"activation_id":   dbus.MakeVariant(uint32(7)),
		"barrier_id":      dbus.MakeVariant(uint32(3)),
		"cursor_position": dbus.MakeVariant(struct{ X, Y float64 }{1930.5, 400.25}),
	})
	// Barrier 3 was never placed, and with no barriers known the ids are taken
	// as reported.
	want := Signal{Kind: Activated, ActivationID: 7, BarrierID: 3, X: 1930.5, Y: 400.25}
	if got := recv(t, s); got != want {
		t.Errorf("Activated: got %+v, want %+v", got, want)
	}

	r.f.emit(t, h, "Deactivated", map[string]dbus.Variant{"activation_id": dbus.MakeVariant(uint32(7))})
	if got, want := recv(t, s), (Signal{Kind: Deactivated, ActivationID: 7}); got != want {
		t.Errorf("Deactivated: got %+v, want %+v", got, want)
	}

	r.f.emit(t, h, "Disabled", nil)
	if got, want := recv(t, s), (Signal{Kind: Disabled}); got != want {
		t.Errorf("Disabled: got %+v, want %+v", got, want)
	}

	r.f.emit(t, h, "ZonesChanged", map[string]dbus.Variant{"zone_set": dbus.MakeVariant(uint32(11))})
	if got, want := recv(t, s), (Signal{Kind: ZonesChanged, ZoneSet: 11}); got != want {
		t.Errorf("ZonesChanged: got %+v, want %+v", got, want)
	}
}

func TestSignalsForOtherSessionsAreIgnored(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})

	r.f.emit(t, "/org/freedesktop/portal/desktop/session/other/x", "Disabled", nil)
	r.f.emit(t, r.f.sessionHandle(), "Deactivated", map[string]dbus.Variant{"activation_id": dbus.MakeVariant(uint32(2))})
	if got := recv(t, s); got.Kind != Deactivated {
		t.Fatalf("got %+v; another session's Disabled leaked through", got)
	}
}

func TestActivatedIDsFollowOurBarriers(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	if _, err := s.SetBarriers(ctxT(t), 1, Barrier{ID: 4, X1: 1, Y1: 0, X2: 1, Y2: 9}); err != nil {
		t.Fatal(err)
	}

	// KWin 6.7.0 reports the two ids in each other's slots.
	r.f.emit(t, r.f.sessionHandle(), "Activated", map[string]dbus.Variant{
		"activation_id": dbus.MakeVariant(uint32(4)),
		"barrier_id":    dbus.MakeVariant(uint32(88)),
	})
	got := recv(t, s)
	if got.BarrierID != 4 || got.ActivationID != 88 {
		t.Errorf("got barrier %d activation %d, want 4 and 88", got.BarrierID, got.ActivationID)
	}
}

func TestActivatedWithoutBarrierIDIsNotCorrected(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	if _, err := s.SetBarriers(ctxT(t), 1, Barrier{ID: 4, X1: 1, Y1: 0, X2: 1, Y2: 9}); err != nil {
		t.Fatal(err)
	}

	// No barrier_id: not triggered by a barrier. The activation id, which here
	// equals our barrier id, must pass through and BarrierID stay 0.
	r.f.emit(t, r.f.sessionHandle(), "Activated", map[string]dbus.Variant{
		"activation_id": dbus.MakeVariant(uint32(4)),
	})
	if got, want := recv(t, s), (Signal{Kind: Activated, ActivationID: 4}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestCorrectBarrier(t *testing.T) {
	one := map[uint32]struct{}{4: {}}
	two := map[uint32]struct{}{4: {}, 5: {}}
	tests := []struct {
		name           string
		ours           map[uint32]struct{}
		barrier, act   uint32
		wantB, wantAct uint32
	}{
		{"valid barrier", two, 5, 9, 5, 9},
		{"swapped ids", two, 9, 5, 5, 9},
		{"unknown barrier, one ours", one, 0, 9, 4, 9},
		{"unknown barrier, several ours", two, 0, 9, 0, 9},
		{"nothing placed", nil, 3, 9, 3, 9},
		// Barrier 0 means "could not tell" and is legal without any swap; an
		// activation id that equals our barrier id must stay the activation.
		{"undetermined barrier, activation equals our id", two, 0, 4, 0, 4},
		{"undetermined barrier, activation equals our only id", one, 0, 4, 4, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, a := correctBarrier(tt.ours, tt.barrier, tt.act)
			if b != tt.wantB || a != tt.wantAct {
				t.Errorf("got barrier %d activation %d, want %d and %d", b, a, tt.wantB, tt.wantAct)
			}
		})
	}
}

func TestEISFDAfterEnableFails(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	ctx := ctxT(t)

	if err := s.Enable(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EISFD(ctx); err == nil {
		t.Fatal("EISFD after Enable succeeded; the portal requires it before")
	}
	if r.f.called("ConnectToEIS") != 0 {
		t.Error("ConnectToEIS reached the portal after Enable")
	}
}

func TestEISFDOnlyOnce(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	ctx := ctxT(t)

	fd, err := s.EISFD(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if _, err := s.EISFD(ctx); err == nil {
		t.Fatal("second EISFD succeeded")
	}
	if r.f.called("ConnectToEIS") != 1 {
		t.Errorf("ConnectToEIS called %d times, want 1", r.f.called("ConnectToEIS"))
	}
}

func TestEISFDIsOwnedByCaller(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})

	fd, err := s.EISFD(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	// The fd works end to end and survives the session, so nothing else
	// holds it.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Write(r.f.eisServer, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2)
	if n, err := syscall.Read(fd, buf); err != nil || string(buf[:n]) != "hi" {
		t.Fatalf("read from returned fd: %q, %v", buf[:n], err)
	}
	if err := syscall.Close(fd); err != nil {
		t.Errorf("close returned fd: %v", err)
	}
}

func TestEnableOrderThenSessionCalls(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	ctx := ctxT(t)

	fd, err := s.EISFD(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if _, err := s.SetBarriers(ctx, 1, Barrier{ID: 1, X1: 0, Y1: 0, X2: 0, Y2: 5}); err != nil {
		t.Fatal(err)
	}
	if err := s.Enable(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx, 12, 100.5, 200.25); err != nil {
		t.Fatal(err)
	}
	if err := s.Disable(ctx); err != nil {
		t.Fatal(err)
	}

	want := []string{"CreateSession2", "Start", "ConnectToEIS", "SetPointerBarriers", "Enable", "Release", "Disable"}
	if got := r.f.callOrder(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %v, want %v", got, want)
	}
	opts := get(r.f, func(f *fakePortal) map[string]dbus.Variant { return f.releaseOpts })
	if got := opts["activation_id"].Value(); got != uint32(12) {
		t.Errorf("activation_id = %v, want uint32 12", got)
	}
	msg := r.mon.call(t, "Release")
	wire := msg.Body[1].(map[string]dbus.Variant)
	if got := wire["cursor_position"].Signature().String(); got != "(dd)" {
		t.Errorf("cursor_position signature = %q, want (dd)", got)
	}
	if got := wire["activation_id"].Signature().String(); got != "u" {
		t.Errorf("activation_id signature = %q, want u", got)
	}
	if got := opts["cursor_position"].Value(); !reflect.DeepEqual(got, []any{100.5, 200.25}) {
		t.Errorf("cursor_position = %v", got)
	}
}

func TestCloseIsIdempotentAndEndsEverything(t *testing.T) {
	r := newRig(t, 2)
	s, err := Open(ctxT(t), r.client, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctxT(t)

	// Concurrent closers must all return, once, with one portal call.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
	}
	wg.Wait()
	if err := s.Close(); err != nil {
		t.Errorf("repeat Close: %v", err)
	}

	requireClosed(t, s)
	if n := get(r.f, func(f *fakePortal) int { return f.sessionCloses }); n != 1 {
		t.Errorf("Session.Close reached the portal %d times, want 1", n)
	}

	if err := s.Enable(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("Enable after Close = %v, want ErrClosed", err)
	}
	if _, err := s.EISFD(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("EISFD after Close = %v, want ErrClosed", err)
	}
	if _, _, err := s.Zones(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("Zones after Close = %v, want ErrClosed", err)
	}
	if _, err := s.SetBarriers(ctx, 1); !errors.Is(err, ErrClosed) {
		t.Errorf("SetBarriers after Close = %v, want ErrClosed", err)
	}
	if err := s.Disable(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("Disable after Close = %v, want ErrClosed", err)
	}
	if err := s.Release(ctx, 1, 0, 0); !errors.Is(err, ErrClosed) {
		t.Errorf("Release after Close = %v, want ErrClosed", err)
	}
}

func TestCloseRemovesItsSubscriptions(t *testing.T) {
	r := newRig(t, 2)
	s, err := Open(ctxT(t), r.client, Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := r.f.sessionHandle()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// With the rules gone the daemon has nothing to route, so a signal sent
	// now must never reach the client connection. Register a probe channel
	// that would see it.
	probe := make(chan *dbus.Signal, 4)
	r.client.Signal(probe)
	defer r.client.RemoveSignal(probe)
	r.f.emit(t, h, "Disabled", nil)
	// Flush: a round trip on the client connection orders after the signal.
	if err := r.client.BusObject().Call("org.freedesktop.DBus.Peer.Ping", 0).Err; err != nil {
		t.Fatal(err)
	}
	select {
	case sig := <-probe:
		t.Fatalf("client connection still receives %s after Close", sig.Name)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestPortalClosingTheSessionClosesSignals(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})

	r.f.closeFromPortal(t)
	requireClosed(t, s)
	if err := s.Close(); err != nil {
		t.Errorf("Close after portal-side close: %v", err)
	}
	if get(r.f, func(f *fakePortal) int { return f.sessionCloses }) != 0 {
		t.Error("Session.Close was called on a session the portal had already closed")
	}
	if err := s.Enable(ctxT(t)); !errors.Is(err, ErrClosed) {
		t.Errorf("Enable = %v, want ErrClosed", err)
	}
}

func TestSignalBurstIsNeverDropped(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	h := r.f.sessionHandle()

	// Nobody reads while the portal sends far more than any channel buffer
	// holds. Activated/Deactivated pairs must all arrive, in order.
	const n = 500
	for i := 1; i <= n; i++ {
		r.f.emit(t, h, "Activated", map[string]dbus.Variant{
			"activation_id": dbus.MakeVariant(uint32(i)),
		})
		r.f.emit(t, h, "Deactivated", map[string]dbus.Variant{
			"activation_id": dbus.MakeVariant(uint32(i)),
		})
	}
	r.f.emit(t, h, "Disabled", nil)

	for i := 1; i <= n; i++ {
		if got := recv(t, s); got.Kind != Activated || got.ActivationID != uint32(i) {
			t.Fatalf("signal %d: got %+v, want Activated %d", i, got, i)
		}
		if got := recv(t, s); got.Kind != Deactivated || got.ActivationID != uint32(i) {
			t.Fatalf("signal %d: got %+v, want Deactivated %d", i, got, i)
		}
	}
	if got := recv(t, s); got.Kind != Disabled {
		t.Fatalf("got %+v, want Disabled", got)
	}

	// The connection is still responsive, so the bus goroutine was never
	// held up by the unread channel.
	if _, _, err := s.Zones(ctxT(t)); err != nil {
		t.Fatalf("Zones after burst: %v", err)
	}
}

func TestZonesChangedBurstCollapses(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	h := r.f.sessionHandle()

	for i := 1; i <= 50; i++ {
		r.f.emit(t, h, "ZonesChanged", map[string]dbus.Variant{"zone_set": dbus.MakeVariant(uint32(i))})
	}
	r.f.emit(t, h, "Disabled", nil)

	var last Signal
	count := 0
	for {
		got := recv(t, s)
		if got.Kind == Disabled {
			break
		}
		count++
		last = got
	}
	if last.ZoneSet != 50 {
		t.Errorf("last ZonesChanged carried zone_set %d, want the latest (50)", last.ZoneSet)
	}
	if count >= 50 {
		t.Errorf("got %d ZonesChanged, expected duplicates to collapse", count)
	}
}

func TestCancelledRequestTellsPortalToClose(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})
	r.f.set(func(f *fakePortal) { f.hold = true }) // the user never answers

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, _, err := s.Zones(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		r.f.mu.Lock()
		n := len(r.f.requestCloses)
		r.f.mu.Unlock()
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Request.Close reached the portal %d times, want 1", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A bus with nobody owning the portal name is what a desktop without
// xdg-desktop-portal looks like: ServiceUnknown.
func TestOpenFailsWithoutPortal(t *testing.T) {
	addr := startBus(t)
	c := dial(t, addr)
	_, err := Open(ctxT(t), c, Options{})
	if !errors.Is(err, ErrPortalUnavailable) {
		t.Fatalf("Open on a bus with no portal = %v, want ErrPortalUnavailable", err)
	}
}

// A portal that does not offer InputCapture at all (X11, older Plasma,
// another desktop) answers the version query with "no such interface".
func TestOpenWithoutInputCaptureInterfaceIsUnavailable(t *testing.T) {
	addr := startBus(t)
	conn := dial(t, addr)
	if _, err := prop.Export(conn, portalPath, map[string]map[string]*prop.Prop{
		"org.freedesktop.portal.Settings": {"version": {Value: uint32(2), Emit: prop.EmitFalse}},
	}); err != nil {
		t.Fatal(err)
	}
	if reply, err := conn.RequestName(portalName, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("own %s: %v, %v", portalName, reply, err)
	}

	_, err := Open(ctxT(t), dial(t, addr), Options{})
	if !errors.Is(err, ErrPortalUnavailable) {
		t.Fatalf("Open without the InputCapture interface = %v, want ErrPortalUnavailable", err)
	}
}

func TestOpenVersionZeroIsUnavailable(t *testing.T) {
	r := newRig(t, 0)
	_, err := Open(ctxT(t), r.client, Options{})
	if !errors.Is(err, ErrPortalUnavailable) {
		t.Fatalf("Open on a version 0 portal = %v, want ErrPortalUnavailable", err)
	}
	if calls := r.f.callOrder(); len(calls) != 0 {
		t.Errorf("calls = %v, want none on a version 0 portal", calls)
	}
}

// A portal that is there but fails for another reason is not "missing":
// the daemon must not tell the user to upgrade Plasma for a timeout.
func TestOpenOtherFailuresAreNotUnavailable(t *testing.T) {
	r := newRig(t, 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Open(ctx, r.client, Options{})
	if err == nil {
		t.Fatal("Open succeeded with a cancelled context")
	}
	if errors.Is(err, ErrPortalUnavailable) {
		t.Errorf("a cancelled Open reads as a missing portal: %v", err)
	}
}

// TestPrivateBusCannotActivateServices guards the test harness itself: a bus
// that could activate services would launch the real desktop's portal backend
// the first time a test called a well-known name nobody owned.
func TestPrivateBusCannotActivateServices(t *testing.T) {
	c := dial(t, startBus(t))

	var names []string
	if err := c.BusObject().Call("org.freedesktop.DBus.ListActivatableNames", 0).Store(&names); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names, []string{"org.freedesktop.DBus"}) {
		t.Fatalf("activatable names = %v, want only org.freedesktop.DBus", names)
	}

	err := c.Object("org.freedesktop.impl.portal.desktop.kde", "/").
		Call("org.freedesktop.DBus.Peer.Ping", 0).Err
	var derr dbus.Error
	if !errors.As(err, &derr) || derr.Name != "org.freedesktop.DBus.Error.ServiceUnknown" {
		t.Fatalf("call to an unowned name = %v, want ServiceUnknown", err)
	}
}

func TestBusLossClosesSignals(t *testing.T) {
	r := newRig(t, 2)
	s := r.open(t, Options{})

	if err := r.client.Close(); err != nil {
		t.Fatal(err)
	}
	requireClosed(t, s)

	ctx := ctxT(t)
	if err := s.Enable(ctx); err == nil {
		t.Error("Enable succeeded after the bus connection was lost")
	}
	if _, _, err := s.Zones(ctx); err == nil {
		t.Error("Zones succeeded after the bus connection was lost")
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close after bus loss: %v", err)
	}
}
