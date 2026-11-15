package ei

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// libei's capability bits, as KWin announces them.
var libeiMasks = map[string]uint64{
	"ei_pointer": 1, "ei_pointer_absolute": 2, "ei_keyboard": 4,
	"ei_touchscreen": 8, "ei_scroll": 16, "ei_button": 32,
}

// rig is a handshaken Client with Run started, plus the server end. The
// server speaks by event name, so scripts read like the protocol.
type rig struct {
	t      *testing.T
	srv    *fakeServer
	c      *Client
	cancel context.CancelFunc
	ch     <-chan Event

	connID uint64
	next   uint64 // next server object id
	seat   uint64
}

func startRig(t *testing.T) *rig {
	t.Helper()
	srv, fd := newFakeServer(t)
	connID := uint64(serverIDBase + 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.send(0, evHandshakeVersion, uint32(1))
		if _, err := srv.readHandshakeRequests(); err != nil {
			t.Errorf("server: %v", err)
			return
		}
		for _, o := range []ifaceVersion{
			{"ei_connection", 1}, {"ei_callback", 1}, {"ei_pingpong", 1},
			{"ei_seat", 2}, {"ei_device", 3}, {"ei_pointer", 1},
			{"ei_pointer_absolute", 1}, {"ei_scroll", 1}, {"ei_button", 1},
			{"ei_keyboard", 1},
		} {
			srv.send(0, evInterfaceVersion, o.Name, o.Version)
		}
		srv.send(0, evConnection, uint32(1), objectID(connID), uint32(1))
	}()
	c, err := Dial(fd, "plasma-mwb")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	<-done

	ctx, cancel := context.WithCancel(context.Background())
	r := &rig{t: t, srv: srv, c: c, cancel: cancel, connID: connID, next: serverIDBase + 10}
	r.ch = c.Run(ctx)
	t.Cleanup(func() {
		cancel()
		for range r.ch { // a closed channel is the loop's last act
		}
		select {
		case <-c.runDone:
		case <-time.After(5 * time.Second):
			t.Error("Run goroutine did not exit")
		}
		c.Close()
	})
	return r
}

// eventOp resolves an event name on an interface to its opcode.
func eventOp(t *testing.T, iface, name string) uint32 {
	t.Helper()
	for i, o := range ifaces[iface].events {
		if o.name == name {
			return uint32(i)
		}
	}
	t.Fatalf("no event %s.%s", iface, name)
	return 0
}

// emit sends the named event on an object.
func (r *rig) emit(obj uint64, iface, name string, args ...any) {
	r.t.Helper()
	r.srv.send(obj, eventOp(r.t, iface, name), args...)
}

func (r *rig) newObj() uint64 { r.next++; return r.next }

// addSeat announces a seat with the given capability masks and finishes it.
func (r *rig) addSeat(masks map[string]uint64) uint64 {
	r.t.Helper()
	id := r.newObj()
	r.seat = id
	r.emit(r.connID, "ei_connection", "seat", objectID(id), uint32(1))
	r.emit(id, "ei_seat", "name", "seat0")
	for _, n := range []string{"ei_pointer", "ei_pointer_absolute", "ei_keyboard", "ei_touchscreen", "ei_scroll", "ei_button"} {
		if m, ok := masks[n]; ok {
			r.emit(id, "ei_seat", "capability", m, n)
		}
	}
	r.emit(id, "ei_seat", "done")
	return id
}

// device is the ids of a scripted device and its sub-interface objects.
type device struct {
	id   uint64
	subs map[string]uint64
}

// addDevice scripts the burst KWin sends for a device and returns its ids.
func (r *rig) addDevice(ifaceNames ...string) device {
	r.t.Helper()
	d := device{id: r.newObj(), subs: map[string]uint64{}}
	r.emit(r.seat, "ei_seat", "device", objectID(d.id), uint32(1))
	r.emit(d.id, "ei_device", "name", "plasma-mwb capture device")
	r.emit(d.id, "ei_device", "device_type", uint32(1))
	for _, n := range ifaceNames {
		d.subs[n] = r.newObj()
		r.emit(d.id, "ei_device", "interface", objectID(d.subs[n]), n, uint32(1))
	}
	r.emit(d.id, "ei_device", "done")
	r.emit(d.id, "ei_device", "resumed", uint32(1))
	return d
}

// events reads exactly n events or fails.
func (r *rig) events(n int) []Event {
	r.t.Helper()
	var out []Event
	for len(out) < n {
		select {
		case ev, ok := <-r.ch:
			if !ok {
				r.t.Fatalf("channel closed after %d of %d events: %v", len(out), n, out)
			}
			out = append(out, ev)
		case <-time.After(5 * time.Second):
			r.t.Fatalf("timed out after %d of %d events: %v", len(out), n, out)
		}
	}
	return out
}

// setUp binds a pointer+keyboard seat and consumes Connected.
func (r *rig) setUp() {
	r.t.Helper()
	r.addSeat(libeiMasks)
	if ev := r.events(1)[0]; ev.Kind != Connected {
		r.t.Fatalf("first event = %v, want Connected", ev)
	}
}

// readRequest reads one client request addressed to an object of the given
// interface.
func (r *rig) readRequest(iface string) request {
	r.t.Helper()
	r.srv.tr.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	h, body, err := r.srv.tr.readMessage()
	if err != nil {
		r.t.Fatalf("reading client request: %v", err)
	}
	reqs := ifaces[iface].requests
	if int(h.Opcode) >= len(reqs) {
		r.t.Fatalf("request opcode %d is not on %s", h.Opcode, iface)
	}
	args, err := decodeArgs(reqs[h.Opcode].sig, body, r.srv.tr.popFD)
	if err != nil {
		r.t.Fatal(err)
	}
	return request{h.Object, h.Opcode, args}
}

// wantClosed asserts the channel yields Disconnected and then closes, and
// returns the Disconnected event.
func (r *rig) wantDisconnected() Event {
	r.t.Helper()
	ev := r.events(1)[0]
	if ev.Kind != Disconnected {
		r.t.Fatalf("got %v, want Disconnected", ev)
	}
	select {
	case extra, ok := <-r.ch:
		if ok {
			r.t.Fatalf("event after Disconnected: %v", extra)
		}
	case <-time.After(5 * time.Second):
		r.t.Fatal("channel not closed after Disconnected")
	}
	return ev
}

func (r *rig) waitExit() {
	r.t.Helper()
	select {
	case <-r.c.runDone:
	case <-time.After(5 * time.Second):
		r.t.Fatal("Run goroutine still running")
	}
}

func TestSeatBindRequestsOnlyPointerAndKeyboard(t *testing.T) {
	r := startRig(t)
	// Sparse, unusual masks: the bind must use what the server announced.
	seat := r.addSeat(map[string]uint64{
		"ei_pointer": 0x10, "ei_pointer_absolute": 0x20, "ei_keyboard": 0x1,
		"ei_touchscreen": 0x2, "ei_scroll": 0x4, "ei_button": 0x8,
	})
	if ev := r.events(1)[0]; ev.Kind != Connected {
		t.Fatalf("got %v, want Connected", ev)
	}
	req := r.readRequest("ei_seat")
	want := request{seat, reqSeatBind, []any{uint64(0x10 | 0x4 | 0x8 | 0x1)}}
	if !reflect.DeepEqual(req, want) {
		t.Errorf("request = %+v, want %+v", req, want)
	}
}

func TestSeatWithoutUsableCapabilitiesIsNotBound(t *testing.T) {
	r := startRig(t)
	r.addSeat(map[string]uint64{"ei_touchscreen": 8, "ei_pointer_absolute": 2})
	// A second, usable seat proves the first one was skipped, not fatal.
	r.addSeat(libeiMasks)
	if ev := r.events(1)[0]; ev.Kind != Connected {
		t.Fatalf("got %v, want Connected", ev)
	}
	if req := r.readRequest("ei_seat"); req.Object != r.seat {
		t.Errorf("first bind went to %#x, want the usable seat %#x", req.Object, r.seat)
	}
}

func TestDeviceAddedCarriesCapabilities(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_pointer", "ei_scroll", "ei_button")
	got := r.events(1)[0]
	want := Event{Kind: DeviceAdded, Device: d.id, Caps: CapPointer | CapScroll | CapButton}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDeviceAddedWaitsForDone(t *testing.T) {
	r := startRig(t)
	r.setUp()
	id := r.newObj()
	r.emit(r.seat, "ei_seat", "device", objectID(id), uint32(1))
	sub := r.newObj()
	r.emit(id, "ei_device", "interface", objectID(sub), "ei_keyboard", uint32(1))
	// Nothing yet: the next event must be the one after done.
	r.emit(id, "ei_device", "done")
	got := r.events(1)[0]
	if got.Kind != DeviceAdded || got.Caps != CapKeyboard {
		t.Errorf("got %+v", got)
	}
}

func TestDeviceRemovedAndStalePointerEvents(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_pointer", "ei_button")
	r.events(1) // DeviceAdded

	r.emit(d.id, "ei_device", "destroyed", uint32(9))
	// The server may still have events in flight for the sub-objects it
	// destroyed along with the device; they are not errors.
	r.emit(d.subs["ei_pointer"], "ei_pointer", "motion_relative", float32(1), float32(1))
	r.emit(d.subs["ei_button"], "ei_button", "destroyed", uint32(10))
	d2 := r.addDevice("ei_pointer")

	got := r.events(2)
	want := []Event{
		{Kind: DeviceRemoved, Device: d.id},
		{Kind: DeviceAdded, Device: d2.id, Caps: CapPointer},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestUnannouncedDeviceDestroyedEmitsNothing(t *testing.T) {
	r := startRig(t)
	r.setUp()
	id := r.newObj()
	r.emit(r.seat, "ei_seat", "device", objectID(id), uint32(1))
	r.emit(id, "ei_device", "destroyed", uint32(1)) // gone before done
	d := r.addDevice("ei_keyboard")
	if got := r.events(1)[0]; got.Kind != DeviceAdded || got.Device != d.id {
		t.Errorf("got %+v, want only the second device", got)
	}
}

func TestPausedAndResumedProduceNoEvents(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_keyboard") // addDevice ends with resumed
	r.emit(d.id, "ei_device", "paused", uint32(2))
	r.emit(d.id, "ei_device", "resumed", uint32(3))
	r.emit(d.id, "ei_device", "frame", uint32(4), uint64(1))
	got := r.events(2)
	if got[0].Kind != DeviceAdded || got[1].Kind != Frame {
		t.Errorf("got %+v", got)
	}
}

func TestStartEmulatingCarriesSequence(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_pointer")
	r.events(1)
	r.emit(d.id, "ei_device", "start_emulating", uint32(7), uint32(3))
	r.emit(d.id, "ei_device", "stop_emulating", uint32(8))
	got := r.events(2)
	want := []Event{
		{Kind: StartEmulating, Device: d.id, Sequence: 3},
		{Kind: StopEmulating, Device: d.id},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestMotionButtonKeyFrameOrder(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_pointer", "ei_button", "ei_keyboard")
	r.events(1)

	r.emit(d.subs["ei_pointer"], "ei_pointer", "motion_relative", float32(3), float32(-2))
	r.emit(d.subs["ei_button"], "ei_button", "button", uint32(0x110), uint32(1))
	r.emit(d.subs["ei_keyboard"], "ei_keyboard", "key", uint32(30), uint32(1))
	r.emit(d.subs["ei_button"], "ei_button", "button", uint32(0x110), uint32(0))
	r.emit(d.subs["ei_keyboard"], "ei_keyboard", "key", uint32(30), uint32(0))
	r.emit(d.id, "ei_device", "frame", uint32(11), uint64(123456))

	got := r.events(6)
	want := []Event{
		{Kind: Motion, Device: d.id, DX: 3, DY: -2},
		{Kind: Button, Device: d.id, Button: 0x110, Pressed: true},
		{Kind: Key, Device: d.id, Key: 30, Pressed: true},
		{Kind: Button, Device: d.id, Button: 0x110, Pressed: false},
		{Kind: Key, Device: d.id, Key: 30, Pressed: false},
		{Kind: Frame, Device: d.id, Timestamp: 123456},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestScrollEvents(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_scroll")
	r.events(1)
	s := d.subs["ei_scroll"]
	r.emit(s, "ei_scroll", "scroll_discrete", int32(0), int32(120))
	r.emit(s, "ei_scroll", "scroll_discrete", int32(-120), int32(0))
	r.emit(s, "ei_scroll", "scroll", float32(1.5), float32(-4))
	r.emit(s, "ei_scroll", "scroll_stop", uint32(0), uint32(1), uint32(0))
	got := r.events(4)
	want := []Event{
		{Kind: ScrollDiscrete, Device: d.id, DY: 120},
		{Kind: ScrollDiscrete, Device: d.id, DX: -120},
		{Kind: Scroll, Device: d.id, DX: 1.5, DY: -4},
		{Kind: ScrollStop, Device: d.id, DY: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// The XML orders the modifiers arguments depressed, locked, latched, group;
// the Event orders them depressed, latched, locked.
func TestModifiersMapArgumentsByName(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_keyboard")
	r.events(1)
	r.emit(d.subs["ei_keyboard"], "ei_keyboard", "modifiers", uint32(5), uint32(1), uint32(2), uint32(4), uint32(3))
	got := r.events(1)[0]
	want := Event{Kind: Modifiers, Device: d.id, Depressed: 1, Locked: 2, Latched: 4, Group: 3}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestAbsoluteMotionIsIgnored(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_pointer_absolute", "ei_button")
	if got := r.events(1)[0]; got.Caps != CapPointerAbsolute|CapButton {
		t.Errorf("caps = %v", got.Caps)
	}
	r.emit(d.subs["ei_pointer_absolute"], "ei_pointer_absolute", "motion_absolute", float32(1), float32(2))
	r.emit(d.id, "ei_device", "frame", uint32(1), uint64(5))
	if got := r.events(1)[0]; got.Kind != Frame {
		t.Errorf("got %+v, want the frame (absolute motion is not forwarded)", got)
	}
}

func TestSerialIsTracked(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_pointer")
	r.events(1)
	r.emit(d.id, "ei_device", "start_emulating", uint32(7), uint32(3))
	r.events(1)
	r.srv.tr.close()
	r.wantDisconnected()
	r.waitExit()
	if r.c.lastSerial != 7 {
		t.Errorf("lastSerial = %d, want 7", r.c.lastSerial)
	}
}

// The keymap fd is unused and must be closed at once. Descriptor numbers get
// recycled, so closure is observed through the pipe instead of the number:
// the test closes its own write end, after which the pipe reads EOF only if
// the client's copy (received over the socket) is gone as well.
func TestKeymapFDIsClosed(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_keyboard")
	r.events(1)

	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(p[0])
	wclosed := false
	defer func() {
		if !wclosed {
			syscall.Close(p[1])
		}
	}()

	buf := make([]byte, 1)
	if _, err := syscall.Read(p[0], buf); err != syscall.EAGAIN {
		t.Fatalf("control: pipe with an open writer read %v, want EAGAIN", err)
	}

	keymap, fds, _ := encodeArgs(uint32(1), uint32(10), fdArg(p[1]))
	frame := marshal(d.subs["ei_keyboard"], eventOp(t, "ei_keyboard", "keymap"), keymap)
	if err := r.srv.tr.writeMessage(frame, fds); err != nil {
		t.Fatal(err)
	}
	syscall.Close(p[1]) // the socket write already duplicated it
	wclosed = true
	// Events are processed in order: once this key event arrives, the
	// keymap before it has been handled.
	r.emit(d.subs["ei_keyboard"], "ei_keyboard", "key", uint32(30), uint32(1))
	if got := r.events(1)[0]; got.Kind != Key {
		t.Fatalf("got %+v", got)
	}

	if n, err := syscall.Read(p[0], buf); n != 0 || err != nil {
		t.Errorf("pipe read = (%d, %v), want EOF: the client still holds the keymap fd", n, err)
	}
}

func TestPingIsAnswered(t *testing.T) {
	r := startRig(t)
	r.setUp()
	r.readRequest("ei_seat") // the bind sent on the way to Connected
	r.emit(r.connID, "ei_connection", "ping", objectID(9000), uint32(1))
	// The client answers on the new object. The XML has no callback data
	// in ping (the EIS ignores what done carries), so it sends zero.
	req := r.readRequest("ei_pingpong")
	want := request{9000, reqPingpongDone, []any{uint64(0)}}
	if !reflect.DeepEqual(req, want) {
		t.Errorf("got %+v, want %+v", req, want)
	}
	// The pingpong object is destroyed by done; the loop carries on.
	d := r.addDevice("ei_keyboard")
	if got := r.events(1)[0]; got.Device != d.id {
		t.Errorf("got %+v", got)
	}
}

func TestDisconnectedClosesChannel(t *testing.T) {
	r := startRig(t)
	r.setUp()
	r.emit(r.connID, "ei_connection", "disconnected", uint32(5), uint32(2), "bye")
	got := r.wantDisconnected()
	if got.Reason != 2 || got.Explanation != "bye" {
		t.Errorf("got %+v", got)
	}
	r.waitExit()
	// The socket is closed too.
	r.srv.tr.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := r.srv.tr.readMessage(); !errors.Is(err, io.EOF) {
		// The seat bind may still be queued ahead of the EOF.
		if _, _, err := r.srv.tr.readMessage(); !errors.Is(err, io.EOF) {
			t.Errorf("server read = %v, want EOF", err)
		}
	}
}

func TestDisconnectedWithNullExplanation(t *testing.T) {
	r := startRig(t)
	r.setUp()
	// A NULL string is length zero on the wire.
	r.srv.tr.writeMessage(marshal(r.connID, eventOp(t, "ei_connection", "disconnected"),
		[]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}), nil)
	got := r.wantDisconnected()
	if got.Reason != 0 || got.Explanation != "" {
		t.Errorf("got %+v", got)
	}
}

func TestContextCancelClosesSocketAndChannel(t *testing.T) {
	r := startRig(t)
	r.setUp()
	r.cancel()
	select {
	case ev, ok := <-r.ch:
		if ok {
			t.Fatalf("event after cancel: %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("channel not closed after cancel")
	}
	r.waitExit()
	for {
		r.srv.tr.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, _, err := r.srv.tr.readMessage(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Errorf("server read = %v, want EOF", err)
			}
			break
		}
	}
}

func TestServerHangupWithoutDisconnectedEvent(t *testing.T) {
	r := startRig(t)
	r.setUp()
	r.srv.tr.close()
	got := r.wantDisconnected()
	if got.Reason != 5 || got.Explanation == "" {
		t.Errorf("got %+v, want reason 5 (transport) with an explanation", got)
	}
}

func TestRunTwiceReportsAndLeavesFirstRunAlone(t *testing.T) {
	r := startRig(t)
	r.setUp()
	second := r.c.Run(context.Background())
	ev, ok := <-second
	if !ok || ev.Kind != Disconnected || !strings.Contains(ev.Explanation, "Run") {
		t.Errorf("second Run first event = %+v, ok=%v", ev, ok)
	}
	if _, ok := <-second; ok {
		t.Error("second Run channel not closed")
	}
	// The first run still works.
	d := r.addDevice("ei_keyboard")
	if got := r.events(1)[0]; got.Device != d.id {
		t.Errorf("got %+v", got)
	}
}

// An event for an object we never saw cannot be decoded, and if it carried
// an fd every later fd would bind to the wrong descriptor, so it ends the
// stream rather than being skipped.
func TestUnknownObjectIsProtocolError(t *testing.T) {
	r := startRig(t)
	r.setUp()
	r.srv.send(serverIDBase+777, 1, uint32(1))
	got := r.wantDisconnected()
	if got.Reason != 3 || !strings.Contains(got.Explanation, "unknown object") {
		t.Errorf("got %+v, want protocol reason 3 mentioning an unknown object", got)
	}
	r.waitExit()
}

func TestUnknownOpcodeIsProtocolError(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_keyboard")
	r.events(1)
	r.srv.send(d.subs["ei_keyboard"], 42)
	got := r.wantDisconnected()
	if got.Reason != 3 || !strings.Contains(got.Explanation, "opcode 42") {
		t.Errorf("got %+v, want protocol reason 3 mentioning opcode 42", got)
	}
	r.waitExit()
}

func TestMalformedEventIsProtocolError(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_keyboard")
	r.events(1)
	r.srv.tr.writeMessage(marshal(d.subs["ei_keyboard"], eventOp(t, "ei_keyboard", "key"), []byte{1, 0, 0, 0}), nil)
	if got := r.wantDisconnected(); got.Reason != 3 {
		t.Errorf("got %+v, want protocol reason 3", got)
	}
}

// Events for objects the client no longer has are skipped, including their
// descriptors, which keeps later fd arguments aligned.
func TestEventForReleasedObjectIsDroppedAndItsFDClosed(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_keyboard")
	r.events(1)
	r.emit(d.id, "ei_device", "destroyed", uint32(1))
	r.events(1) // DeviceRemoved

	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(p[0])
	keymap, fds, _ := encodeArgs(uint32(1), uint32(10), fdArg(p[1]))
	frame := marshal(d.subs["ei_keyboard"], eventOp(t, "ei_keyboard", "keymap"), keymap)
	if err := r.srv.tr.writeMessage(frame, fds); err != nil {
		t.Fatal(err)
	}
	syscall.Close(p[1])

	d2 := r.addDevice("ei_keyboard")
	if got := r.events(1)[0]; got.Kind != DeviceAdded || got.Device != d2.id {
		t.Fatalf("got %+v", got)
	}
	if n, err := syscall.Read(p[0], make([]byte, 1)); n != 0 || err != nil {
		t.Errorf("pipe read = (%d, %v), want EOF: fd of a dropped event leaked", n, err)
	}
}

func TestReleasedObjectWithUnknownOpcodeIsProtocolError(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_keyboard")
	r.events(1)
	r.emit(d.id, "ei_device", "destroyed", uint32(1))
	r.events(1)
	r.srv.send(d.subs["ei_keyboard"], 42)
	if got := r.wantDisconnected(); got.Reason != 3 {
		t.Errorf("got %+v", got)
	}
}

func TestRegionMappingIDNeedsDeviceVersion2(t *testing.T) {
	r := startRig(t)
	r.setUp()
	id := r.newObj()
	r.emit(r.seat, "ei_seat", "device", objectID(id), uint32(1)) // version 1
	r.emit(id, "ei_device", "region_mapping_id", "x")
	if got := r.wantDisconnected(); got.Reason != 3 || !strings.Contains(got.Explanation, "region_mapping_id") {
		t.Errorf("got %+v", got)
	}
}

func TestInterfaceNotNegotiatedIsProtocolError(t *testing.T) {
	r := startRig(t)
	r.setUp()
	id := r.newObj()
	r.emit(r.seat, "ei_seat", "device", objectID(id), uint32(1))
	// ei_touchscreen was never advertised.
	r.srv.send(id, eventOp(t, "ei_device", "interface"), objectID(r.newObj()), "ei_touchscreen", uint32(1))
	if got := r.wantDisconnected(); got.Reason != 3 {
		t.Errorf("got %+v", got)
	}
}

// Input must never be dropped when the consumer is slow: the reader blocks.
func TestSlowConsumerLosesNothing(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_pointer")
	r.events(1)

	const n = 3 * eventBuffer
	go func() {
		for i := 0; i < n; i++ {
			r.emit(d.subs["ei_pointer"], "ei_pointer", "motion_relative", float32(i), float32(0))
		}
	}()
	time.Sleep(100 * time.Millisecond) // let the channel fill and the reader block
	got := r.events(n)
	for i, ev := range got {
		if ev.Kind != Motion || ev.DX != float32(i) {
			t.Fatalf("event %d = %+v: out of order or dropped", i, ev)
		}
	}
}

func TestCancelUnblocksReaderStuckOnFullChannel(t *testing.T) {
	r := startRig(t)
	r.setUp()
	d := r.addDevice("ei_pointer")
	r.events(1)
	for i := 0; i < eventBuffer+10; i++ {
		r.emit(d.subs["ei_pointer"], "ei_pointer", "motion_relative", float32(1), float32(1))
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(r.ch) < cap(r.ch) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(r.ch) < cap(r.ch) {
		t.Fatal("channel never filled")
	}
	time.Sleep(50 * time.Millisecond) // the loop is now blocked in emit
	r.cancel()
	r.waitExit()
}
