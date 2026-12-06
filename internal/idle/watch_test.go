package idle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// socketPair returns the two ends of a connected unix stream socket.
func socketPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	var conns [2]net.Conn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "sock")
		c, err := net.FileConn(f) // dups fd
		f.Close()
		if err != nil {
			t.Fatalf("FileConn: %v", err)
		}
		t.Cleanup(func() { c.Close() })
		conns[i] = c
	}
	return conns[0], conns[1]
}

// fakeCompositor is the server end of a socketpair. It speaks through the
// same codec as the client, so a wire bug shows up as a protocol mismatch.
type fakeCompositor struct {
	conn net.Conn
	r    *reader
}

func newFakeCompositor(t *testing.T) (*fakeCompositor, net.Conn) {
	t.Helper()
	client, server := socketPair(t)
	return &fakeCompositor{conn: server, r: newReader(server)}, client
}

func (c *fakeCompositor) send(object uint32, opcode uint16, args []byte) error {
	_, err := c.conn.Write(message(object, opcode, args))
	return err
}

// expect reads the next client request and checks its target and opcode.
func (c *fakeCompositor) expect(object uint32, opcode uint16) (*decoder, error) {
	h, body, err := c.r.readMessage()
	if err != nil {
		return nil, err
	}
	if h.Object != object || h.Opcode != opcode {
		return nil, fmt.Errorf("got request %d.%d, want %d.%d", h.Object, h.Opcode, object, opcode)
	}
	return &decoder{b: body}, nil
}

// expectNewID reads a request whose only argument is a new_id.
func (c *fakeCompositor) expectNewID(object uint32, opcode uint16) (uint32, error) {
	d, err := c.expect(object, opcode)
	if err != nil {
		return 0, err
	}
	id := d.uint32()
	return id, d.finish()
}

// advertise answers get_registry + sync with the given globals and returns
// the registry id the client chose.
func (c *fakeCompositor) advertise(globals ...global) (uint32, error) {
	registry, err := c.expectNewID(1, 1) // wl_display.get_registry
	if err != nil {
		return 0, fmt.Errorf("get_registry: %w", err)
	}
	cb, err := c.expectNewID(1, 0) // wl_display.sync
	if err != nil {
		return 0, fmt.Errorf("sync: %w", err)
	}
	// One write: a client that gives up on done (ErrUnsupported) closes the
	// socket, and a later write here would fail with EPIPE.
	var b []byte
	for _, g := range globals {
		args := appendString(appendUint32(nil, g.Name), g.Interface)
		b = append(b, message(registry, 0, appendUint32(args, g.Version))...)
	}
	b = append(b, message(cb, 0, appendUint32(nil, 1))...) // wl_callback.done
	b = append(b, message(1, 1, appendUint32(nil, cb))...) // wl_display.delete_id
	_, err = c.conn.Write(b)
	return registry, err
}

type bindRequest struct {
	Name      uint32
	Interface string
	Version   uint32
	ID        uint32
}

// setup is what the client asked for after the globals were advertised.
type setup struct {
	Binds        map[string]bindRequest
	Notification uint32 // new_id of the ext_idle_notification_v1
	TimeoutMS    uint32
	Seat         uint32
	Callback     uint32 // the wl_callback of the sync after creating it
}

// readSetup reads the two binds, get_input_idle_notification and the sync
// that follows it, without answering the sync.
func (c *fakeCompositor) readSetup(registry uint32) (setup, error) {
	s := setup{Binds: map[string]bindRequest{}}
	for range 2 {
		d, err := c.expect(registry, 0) // wl_registry.bind
		if err != nil {
			return s, fmt.Errorf("bind: %w", err)
		}
		b := bindRequest{Name: d.uint32(), Interface: d.string(), Version: d.uint32(), ID: d.uint32()}
		if err := d.finish(); err != nil {
			return s, err
		}
		s.Binds[b.Interface] = b
	}
	n, ok := s.Binds["ext_idle_notifier_v1"]
	if !ok {
		return s, fmt.Errorf("notifier not bound: %+v", s.Binds)
	}
	d, err := c.expect(n.ID, 2) // get_input_idle_notification
	if err != nil {
		return s, fmt.Errorf("get_input_idle_notification: %w", err)
	}
	s.Notification, s.TimeoutMS, s.Seat = d.uint32(), d.uint32(), d.uint32()
	if err := d.finish(); err != nil {
		return s, err
	}
	s.Callback, err = c.expectNewID(1, 0)
	if err != nil {
		return s, fmt.Errorf("sync: %w", err)
	}
	return s, nil
}

var (
	seatV9     = global{Name: 2, Interface: "wl_seat", Version: 9}
	notifierV2 = global{Name: 3, Interface: "ext_idle_notifier_v1", Version: 2}
)

// startWatch runs Watch in the background and returns its result channel.
func startWatch(ctx context.Context, conn net.Conn, timeout time.Duration, out chan<- Event) <-chan error {
	errc := make(chan error, 1)
	go func() { errc <- Watch(ctx, conn, timeout, out) }()
	return errc
}

func receive(t *testing.T, out <-chan Event) Event {
	t.Helper()
	select {
	case ev := <-out:
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for an event")
		return Event{}
	}
}

func waitErr(t *testing.T, errc <-chan error, within time.Duration) error {
	t.Helper()
	select {
	case err := <-errc:
		return err
	case <-time.After(within):
		t.Fatalf("Watch did not return within %v", within)
		return nil
	}
}

// fake runs the compositor script in a goroutine and fails the test with its
// error, if any, once the test ends.
func fake(t *testing.T, script func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- script() }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Errorf("fake compositor: %v", err)
		}
	})
}

func TestWatchBindsAndReportsTransitions(t *testing.T) {
	comp, conn := newFakeCompositor(t)
	got := make(chan setup, 1)
	fake(t, func() error {
		registry, err := comp.advertise(
			global{Name: 1, Interface: "wl_output", Version: 4},
			seatV9,
			notifierV2,
			global{Name: 4, Interface: "wl_seat", Version: 9}, // a second seat: ignored
		)
		if err != nil {
			return err
		}
		s, err := comp.readSetup(registry)
		got <- s
		if err != nil {
			return err
		}
		// Noise the client must skip: a seat event and an unknown object.
		if err := comp.send(s.Binds["wl_seat"].ID, 0, appendUint32(nil, 3)); err != nil {
			return err
		}
		if err := comp.send(99, 7, appendString(nil, "whatever")); err != nil {
			return err
		}
		if err := comp.send(s.Callback, 0, appendUint32(nil, 2)); err != nil {
			return err
		}
		if err := comp.send(s.Notification, 0, nil); err != nil { // idled
			return err
		}
		return comp.send(s.Notification, 1, nil) // resumed
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Event)
	before := time.Now()
	errc := startWatch(ctx, conn, 5*time.Second, out)

	s := <-got
	seat, notifier := s.Binds["wl_seat"], s.Binds["ext_idle_notifier_v1"]
	if seat.Name != 2 || seat.Version != 1 {
		t.Errorf("seat bind = %+v, want name 2 (the first seat) at version 1", seat)
	}
	if notifier.Name != 3 || notifier.Version != 2 {
		t.Errorf("notifier bind = %+v, want name 3 at version 2", notifier)
	}
	if s.TimeoutMS != 5000 {
		t.Errorf("timeout = %d ms, want 5000", s.TimeoutMS)
	}
	if s.Seat != seat.ID || seat.ID < 2 {
		t.Errorf("notification seat = %d, want the bound seat id %d", s.Seat, seat.ID)
	}

	for _, want := range []Kind{Started, Idled, Resumed} {
		ev := receive(t, out)
		if ev.Kind != want {
			t.Fatalf("event %v, want %v", ev.Kind, want)
		}
		if ev.At.Before(before) {
			t.Errorf("%v: At = %v, earlier than the test", ev.Kind, ev.At)
		}
	}

	cancel()
	if err := waitErr(t, errc, time.Second); err != nil {
		t.Errorf("Watch after cancel = %v, want nil", err)
	}
}

func TestWatchStartedComesFirst(t *testing.T) {
	// An idled that arrives before the sync completes is still reported
	// after Started.
	comp, conn := newFakeCompositor(t)
	fake(t, func() error {
		registry, err := comp.advertise(seatV9, notifierV2)
		if err != nil {
			return err
		}
		s, err := comp.readSetup(registry)
		if err != nil {
			return err
		}
		if err := comp.send(s.Notification, 0, nil); err != nil {
			return err
		}
		return comp.send(s.Callback, 0, appendUint32(nil, 2))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Event, 4)
	errc := startWatch(ctx, conn, time.Second, out)
	for _, want := range []Kind{Started, Idled} {
		if ev := receive(t, out); ev.Kind != want {
			t.Fatalf("event %v, want %v", ev.Kind, want)
		}
	}
	cancel()
	waitErr(t, errc, time.Second)
}

func TestWatchUnsupportedWithoutV2(t *testing.T) {
	cases := map[string][]global{
		"notifier v1": {seatV9, {Name: 3, Interface: "ext_idle_notifier_v1", Version: 1}},
		"absent":      {seatV9},
	}
	for name, globals := range cases {
		t.Run(name, func(t *testing.T) {
			comp, conn := newFakeCompositor(t)
			fake(t, func() error {
				_, err := comp.advertise(globals...)
				return err
			})
			out := make(chan Event, 1)
			err := waitErr(t, startWatch(context.Background(), conn, time.Second, out), 2*time.Second)
			if !errors.Is(err, ErrUnsupported) {
				t.Errorf("err = %v, want ErrUnsupported", err)
			}
			if len(out) != 0 {
				t.Errorf("sent %v without a notifier", <-out)
			}
		})
	}
}

func TestWatchReportsDisplayError(t *testing.T) {
	comp, conn := newFakeCompositor(t)
	fake(t, func() error {
		registry, err := comp.advertise(seatV9, notifierV2)
		if err != nil {
			return err
		}
		s, err := comp.readSetup(registry)
		if err != nil {
			return err
		}
		args := appendUint32(appendUint32(nil, s.Notification), 0)
		return comp.send(1, 0, appendString(args, "invalid timeout"))
	})

	out := make(chan Event, 1)
	err := waitErr(t, startWatch(context.Background(), conn, time.Second, out), 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "wl_display error") || !strings.Contains(err.Error(), "invalid timeout") {
		t.Errorf("err = %v, want a wl_display error carrying the message", err)
	}
	if len(out) != 0 {
		t.Errorf("sent %v although creating the notification failed", <-out)
	}
}

// started brings a client up to Started and returns the compositor.
func started(t *testing.T, ctx context.Context, out chan Event) (*fakeCompositor, <-chan error) {
	t.Helper()
	comp, conn := newFakeCompositor(t)
	ready := make(chan struct{})
	fake(t, func() error {
		defer close(ready)
		registry, err := comp.advertise(seatV9, notifierV2)
		if err != nil {
			return err
		}
		s, err := comp.readSetup(registry)
		if err != nil {
			return err
		}
		return comp.send(s.Callback, 0, appendUint32(nil, 2))
	})
	errc := startWatch(ctx, conn, time.Second, out)
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("fake compositor did not finish advertising")
	}
	return comp, errc
}

func TestWatchEOF(t *testing.T) {
	out := make(chan Event, 1)
	comp, errc := started(t, context.Background(), out)
	if ev := receive(t, out); ev.Kind != Started {
		t.Fatalf("event %v, want Started", ev.Kind)
	}
	comp.conn.Close()
	if err := waitErr(t, errc, 2*time.Second); !errors.Is(err, io.EOF) {
		t.Errorf("err = %v, want io.EOF", err)
	}
}

func TestWatchStopsOnContextCancel(t *testing.T) {
	t.Run("blocked reading", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := make(chan Event, 1)
		comp, errc := started(t, ctx, out)
		if ev := receive(t, out); ev.Kind != Started {
			t.Fatalf("event %v, want Started", ev.Kind)
		}
		cancel()
		if err := waitErr(t, errc, time.Second); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
		// Watch closed its end, so the compositor sees the client go.
		comp.conn.SetReadDeadline(time.Now().Add(time.Second))
		if _, _, err := comp.r.readMessage(); !errors.Is(err, io.EOF) {
			t.Errorf("compositor read after cancel: %v, want io.EOF", err)
		}
	})

	t.Run("blocked sending", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := make(chan Event) // nobody receives
		_, errc := started(t, ctx, out)
		cancel()
		if err := waitErr(t, errc, time.Second); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})
}

func TestWatchRejectsBadTimeout(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second, time.Microsecond} {
		_, conn := socketPair(t)
		if err := Watch(context.Background(), conn, d, make(chan Event)); err == nil {
			t.Errorf("timeout %v accepted", d)
		}
	}
}

func TestSocketPath(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")

	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	if p, err := SocketPath(); err != nil || p != "/run/user/1000/wayland-1" {
		t.Errorf("relative: %q, %v", p, err)
	}

	t.Setenv("WAYLAND_DISPLAY", "/tmp/x")
	if p, err := SocketPath(); err != nil || p != "/tmp/x" {
		t.Errorf("absolute: %q, %v", p, err)
	}

	os.Unsetenv("WAYLAND_DISPLAY") // t.Setenv above restores it afterwards
	if _, err := SocketPath(); !errors.Is(err, ErrNoSession) {
		t.Errorf("unset: err = %v, want ErrNoSession", err)
	}

	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	os.Unsetenv("XDG_RUNTIME_DIR")
	if _, err := SocketPath(); err == nil {
		t.Error("relative display without XDG_RUNTIME_DIR accepted")
	}
}
