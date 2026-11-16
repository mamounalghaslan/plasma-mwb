package ei

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
)

// eventBuffer is the capacity of the channel Run returns. It absorbs bursts
// (a 1 kHz mouse produces a motion and a frame per millisecond) while the
// consumer is busy; beyond it the reader blocks, it never drops.
const eventBuffer = 256

// ei_connection.disconnect_reason values we report ourselves.
const (
	reasonProtocol  uint32 = 3
	reasonTransport uint32 = 5
)

var (
	// errDisconnected ends the loop after the server's disconnected event has
	// been delivered.
	errDisconnected = errors.New("ei: server disconnected")
	// errStopped ends the loop because Run's context is done.
	errStopped = errors.New("ei: stopped")
)

// protocolError is the server doing something the protocol forbids or that
// we cannot make sense of. It ends the stream.
type protocolError struct{ msg string }

func (e *protocolError) Error() string { return "ei: protocol error: " + e.msg }

func protocolf(format string, args ...any) error {
	return &protocolError{fmt.Sprintf(format, args...)}
}

// Run reads the connection until it ends and returns the events in order.
// The channel is closed when the loop is done: after a Disconnected event if
// the server or the transport ended the session, or without one when ctx is
// cancelled (nobody is waiting for it then). Cancelling ctx closes the socket.
//
// Run takes over the Client's read side and may be called once. A second call
// does not touch the first: it returns a channel that yields one Disconnected
// event explaining that and is then closed.
//
// A slow consumer stalls the reader (and, through the socket, the server)
// rather than losing events; ctx cancellation unblocks it. Drain the channel
// until it closes if you need every event up to the end.
func (c *Client) Run(ctx context.Context) <-chan Event {
	if !c.running.CompareAndSwap(false, true) {
		out := make(chan Event, 1)
		out <- Event{Kind: Disconnected, Reason: reasonProtocol, Explanation: "ei: Run was already called on this client"}
		close(out)
		return out
	}
	out := make(chan Event, eventBuffer)
	go c.run(ctx, out)
	return out
}

func (c *Client) run(ctx context.Context, out chan<- Event) {
	// Cancelling ctx must wake a read blocked in the socket.
	stopWatch, watchDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			c.Close()
		case <-stopWatch:
		}
	}()
	defer func() {
		close(stopWatch)
		<-watchDone
		c.Close()
		close(out)
		close(c.runDone)
	}()

	emit := func(ev Event) error {
		select {
		case out <- ev:
			return nil
		case <-ctx.Done():
			return errStopped
		}
	}

	s := newSession(c)
	var err error
	for {
		var m message
		if m, err = c.recv(); err != nil {
			break
		}
		if err = s.handle(m, emit); err != nil {
			break
		}
	}

	if ctx.Err() != nil || errors.Is(err, errStopped) || errors.Is(err, errDisconnected) {
		return
	}
	reason := reasonProtocol
	if isTransportError(err) {
		reason = reasonTransport
	}
	emit(Event{Kind: Disconnected, Reason: reason, Explanation: err.Error()})
}

// isTransportError tells a dead socket from a broken protocol.
func isTransportError(err error) bool {
	var ne net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.As(err, &ne)
}

// Capabilities by interface name. We bind (see bindCaps) pointer, scroll,
// button and keyboard; absolute pointers and touch are never requested, so
// KWin does not create the devices for them.
var capOf = map[string]Cap{
	"ei_pointer":          CapPointer,
	"ei_pointer_absolute": CapPointerAbsolute,
	"ei_keyboard":         CapKeyboard,
	"ei_scroll":           CapScroll,
	"ei_button":           CapButton,
}

var bindIfaces = []string{"ei_pointer", "ei_scroll", "ei_button", "ei_keyboard"}

// session is the loop's view of the server's objects. Only the loop
// goroutine touches it.
type session struct {
	c *Client

	seats     map[uint64]map[string]uint64 // seat id -> interface name -> capability mask
	devices   map[uint64]*deviceState
	subs      map[uint64]uint64 // sub-interface object id -> owning device id
	connected bool
}

type deviceState struct {
	caps      Cap
	announced bool // DeviceAdded was emitted
	subs      []uint64
}

func newSession(c *Client) *session {
	return &session{
		c:       c,
		seats:   map[uint64]map[string]uint64{},
		devices: map[uint64]*deviceState{},
		subs:    map[uint64]uint64{},
	}
}

// negotiated returns the version to use for an object the server announced
// as (name, serverVersion): never above what the handshake settled on.
func (s *session) negotiated(name string, serverVersion uint32) (uint32, error) {
	have := s.c.versions[name]
	if have == 0 {
		return 0, protocolf("server announced a %s object but the interface was not negotiated", name)
	}
	return min(serverVersion, have), nil
}

func (s *session) noteSerial(v any) { s.c.lastSerial = v.(uint32) }

// closeFDs releases descriptors a handler did not take.
func closeFDs(args []any) {
	for _, a := range args {
		if f, ok := a.(fdArg); ok {
			syscall.Close(int(f))
		}
	}
}

// handle processes one message and emits the events it produces.
//
// Anything that is not an event of a known object is fatal: if it carried a
// descriptor we cannot know, and descriptors are matched to fd arguments by
// order, so every later one would bind to the wrong descriptor. The exception
// is a late event for an object released earlier, which the protocol allows
// (the server destroys an object asynchronously); those are decoded and
// dropped.
func (s *session) handle(m message, emit func(Event) error) error {
	defer closeFDs(m.Args)
	if m.Iface == "" {
		return protocolf("event %d for unknown object %#x", m.Opcode, m.Object)
	}
	if m.Args == nil {
		return protocolf("unknown event opcode %d for %s object %#x", m.Opcode, m.Iface, m.Object)
	}
	if m.Released {
		return nil
	}
	name := ifaces[m.Iface].events[m.Opcode].name
	switch m.Iface {
	case "ei_connection":
		return s.connectionEvent(name, m.Args, emit)
	case "ei_seat":
		return s.seatEvent(m.Object, name, m.Args, emit)
	case "ei_device":
		return s.deviceEvent(m, name, emit)
	case "ei_pointer", "ei_pointer_absolute", "ei_scroll", "ei_button", "ei_keyboard":
		return s.subEvent(m, name, emit)
	}
	// ei_callback and ei_pingpong objects never receive events we track.
	return nil
}

func (s *session) connectionEvent(name string, a []any, emit func(Event) error) error {
	switch name {
	case "disconnected":
		s.noteSerial(a[0])
		if err := emit(Event{Kind: Disconnected, Reason: a[1].(uint32), Explanation: a[2].(string)}); err != nil {
			return err
		}
		return errDisconnected
	case "seat":
		id := uint64(a[0].(objectID))
		v, err := s.negotiated("ei_seat", a[1].(uint32))
		if err != nil {
			return err
		}
		if err := s.c.register(id, "ei_seat", v); err != nil {
			return protocolf("seat object: %v", err)
		}
		s.seats[id] = map[string]uint64{}
	case "ping":
		id := uint64(a[0].(objectID))
		v, err := s.negotiated("ei_pingpong", a[1].(uint32))
		if err != nil {
			return err
		}
		if err := s.c.register(id, "ei_pingpong", v); err != nil {
			return protocolf("pingpong object: %v", err)
		}
		// The EIS ignores the callback data, and ping carries none to echo.
		err = s.c.send(id, reqPingpongDone, uint64(0))
		s.c.release(id) // done destroys the object
		return err
	case "invalid_object":
		// The server did not know an object we sent a request to, most
		// likely because it destroyed it a moment before. We keep no state
		// that depends on our requests, so there is nothing to unwind.
		s.noteSerial(a[0])
	}
	return nil
}

func (s *session) seatEvent(id uint64, name string, a []any, emit func(Event) error) error {
	caps, ok := s.seats[id]
	if !ok {
		return protocolf("event for seat %#x which has no state", id)
	}
	switch name {
	case "destroyed":
		s.noteSerial(a[0])
		s.c.release(id)
		delete(s.seats, id)
	case "capability":
		caps[a[1].(string)] = a[0].(uint64)
	case "done":
		var mask uint64
		for _, n := range bindIfaces {
			mask |= caps[n]
		}
		if mask == 0 {
			return nil // nothing here we can use
		}
		if err := s.c.send(id, reqSeatBind, mask); err != nil {
			return err
		}
		if !s.connected {
			s.connected = true
			return emit(Event{Kind: Connected})
		}
	case "device":
		devID := uint64(a[0].(objectID))
		v, err := s.negotiated("ei_device", a[1].(uint32))
		if err != nil {
			return err
		}
		if err := s.c.register(devID, "ei_device", v); err != nil {
			return protocolf("device object: %v", err)
		}
		s.devices[devID] = &deviceState{}
	}
	return nil
}

func (s *session) deviceEvent(m message, name string, emit func(Event) error) error {
	id, a := m.Object, m.Args
	d, ok := s.devices[id]
	if !ok {
		return protocolf("event for device %#x which has no state", id)
	}
	switch name {
	case "destroyed":
		s.noteSerial(a[0])
		for _, sub := range d.subs {
			s.c.release(sub)
			delete(s.subs, sub)
		}
		s.c.release(id)
		delete(s.devices, id)
		if d.announced {
			return emit(Event{Kind: DeviceRemoved, Device: id})
		}
	case "interface":
		subID, iface := uint64(a[0].(objectID)), a[1].(string)
		capability, ok := capOf[iface]
		if !ok {
			return protocolf("device %#x announced interface %s, which we did not bind", id, iface)
		}
		v, err := s.negotiated(iface, a[2].(uint32))
		if err != nil {
			return err
		}
		if err := s.c.register(subID, iface, v); err != nil {
			return protocolf("%s object: %v", iface, err)
		}
		d.caps |= capability
		d.subs = append(d.subs, subID)
		s.subs[subID] = id
	case "done":
		d.announced = true
		return emit(Event{Kind: DeviceAdded, Device: id, Caps: d.caps})
	case "resumed", "paused":
		// Both reset nothing we keep: the consumer learns of a capture
		// through start/stop_emulating.
		s.noteSerial(a[0])
	case "start_emulating":
		s.noteSerial(a[0])
		return emit(Event{Kind: StartEmulating, Device: id, Sequence: a[1].(uint32)})
	case "stop_emulating":
		s.noteSerial(a[0])
		return emit(Event{Kind: StopEmulating, Device: id})
	case "frame":
		s.noteSerial(a[0])
		return emit(Event{Kind: Frame, Device: id, Timestamp: a[1].(uint64)})
	case "region_mapping_id":
		if m.Version < 2 {
			return protocolf("ei_device.region_mapping_id needs ei_device version 2, object %#x has version %d", id, m.Version)
		}
	}
	return nil
}

// subEvent handles events of a device's sub-interfaces (pointer, scroll,
// button, keyboard).
func (s *session) subEvent(m message, name string, emit func(Event) error) error {
	dev, ok := s.subs[m.Object]
	if !ok {
		return protocolf("event for %s object %#x which belongs to no device", m.Iface, m.Object)
	}
	a := m.Args
	switch m.Iface + "." + name {
	case "ei_pointer.destroyed", "ei_pointer_absolute.destroyed", "ei_scroll.destroyed",
		"ei_button.destroyed", "ei_keyboard.destroyed":
		s.noteSerial(a[0])
		s.c.release(m.Object)
		delete(s.subs, m.Object)
	case "ei_pointer.motion_relative":
		return emit(Event{Kind: Motion, Device: dev, DX: a[0].(float32), DY: a[1].(float32)})
	case "ei_scroll.scroll":
		return emit(Event{Kind: Scroll, Device: dev, DX: a[0].(float32), DY: a[1].(float32)})
	case "ei_scroll.scroll_discrete":
		return emit(Event{Kind: ScrollDiscrete, Device: dev, DX: float32(a[0].(int32)), DY: float32(a[1].(int32))})
	case "ei_scroll.scroll_stop":
		// is_cancel is folded into the stop: the consumer ends the scroll
		// either way.
		return emit(Event{Kind: ScrollStop, Device: dev, DX: float32(a[0].(uint32)), DY: float32(a[1].(uint32))})
	case "ei_button.button":
		return emit(Event{Kind: Button, Device: dev, Button: a[0].(uint32), Pressed: a[1].(uint32) != 0})
	case "ei_keyboard.key":
		return emit(Event{Kind: Key, Device: dev, Key: a[0].(uint32), Pressed: a[1].(uint32) != 0})
	case "ei_keyboard.modifiers":
		// Wire order is depressed, locked, latched, group.
		s.noteSerial(a[0])
		return emit(Event{Kind: Modifiers, Device: dev,
			Depressed: a[1].(uint32), Locked: a[2].(uint32), Latched: a[3].(uint32), Group: a[4].(uint32)})
	case "ei_keyboard.keymap":
		// Unused: we forward evdev keycodes, not keysyms. The descriptor is
		// closed with the message's other fd arguments (see handle).
	}
	// ei_pointer_absolute.motion_absolute lands here: we never bind it.
	return nil
}
