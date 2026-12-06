package idle

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Kind says what happened to the user's input.
type Kind int

const (
	// Started: the idle notification exists; nothing is known yet about
	// the user, who counts as active until Idled says otherwise.
	Started Kind = iota
	// Idled: no keyboard or mouse input for the timeout.
	Idled
	// Resumed: input again after Idled.
	Resumed
)

func (k Kind) String() string {
	switch k {
	case Started:
		return "Started"
	case Idled:
		return "Idled"
	case Resumed:
		return "Resumed"
	}
	return fmt.Sprintf("Kind(%d)", int(k))
}

// Event is one transition, stamped when Watch received it.
type Event struct {
	Kind Kind
	At   time.Time
}

var (
	ErrUnsupported = errors.New("idle: compositor lacks ext_idle_notifier_v1 version 2")
	ErrNoSession   = errors.New("idle: no Wayland session (WAYLAND_DISPLAY is not set)")
)

// Object ids. wl_display is always 1; the client chooses the rest, and a
// watcher creates the same handful of objects every time, so they are fixed.
// Ids are never reused, so wl_display.delete_id needs no handling.
const (
	idDisplay      = 1
	idRegistry     = 2
	idGlobalsSync  = 3 // wl_callback: all globals have been announced
	idSeat         = 4
	idNotifier     = 5
	idNotification = 6
	idSetupSync    = 7 // wl_callback: the notification was created
)

// Opcodes.
const (
	reqDisplaySync        = 0 // wl_display.sync(new_id callback)
	reqDisplayGetRegistry = 1 // wl_display.get_registry(new_id)
	evDisplayError        = 0 // wl_display.error(object, code, message)

	reqRegistryBind  = 0 // wl_registry.bind(name, interface, version, id)
	evRegistryGlobal = 0 // wl_registry.global(name, interface, version)

	evCallbackDone = 0 // wl_callback.done(u32)

	reqGetInputIdleNotification = 2 // ext_idle_notifier_v1(new_id, timeout_ms, seat)

	evNotificationIdled   = 0
	evNotificationResumed = 1
)

const (
	seatInterface     = "wl_seat"
	seatVersion       = 1 // only its id is needed
	notifierInterface = "ext_idle_notifier_v1"
	notifierVersion   = 2 // get_input_idle_notification is new in v2
)

// SocketPath returns the compositor socket: $WAYLAND_DISPLAY if it is an
// absolute path, else $XDG_RUNTIME_DIR/$WAYLAND_DISPLAY.
func SocketPath() (string, error) {
	display := os.Getenv("WAYLAND_DISPLAY")
	if display == "" {
		return "", ErrNoSession
	}
	if filepath.IsAbs(display) {
		return display, nil
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return "", errors.New("idle: XDG_RUNTIME_DIR is not set")
	}
	return filepath.Join(dir, display), nil
}

// Watch asks the compositor on conn to report when keyboard and mouse input
// has stopped for timeout, and when it starts again. It sends Started once
// the notification exists, then Idled and Resumed as they arrive, blocking on
// out until it is received or ctx is done.
//
// Watch owns conn and closes it before returning; it also closes it as soon
// as ctx is done, to interrupt a blocked read. It returns nil only when ctx is
// done; ErrUnsupported if the compositor lacks ext_idle_notifier_v1 version
// 2; an error wrapping io.EOF if the compositor goes away; and a
// "wl_display error: ..." error if the compositor rejects a request.
func Watch(ctx context.Context, conn net.Conn, timeout time.Duration, out chan<- Event) error {
	defer conn.Close()
	ms := timeout.Milliseconds()
	if ms <= 0 || ms > math.MaxUint32 {
		return fmt.Errorf("idle: timeout %v out of range", timeout)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	w := &watcher{ctx: ctx, conn: conn, r: newReader(conn), out: out}
	err := w.run(uint32(ms))
	if ctx.Err() != nil {
		return nil
	}
	return err
}

type watcher struct {
	ctx  context.Context
	conn net.Conn
	r    *reader
	out  chan<- Event
}

func (w *watcher) run(timeoutMS uint32) error {
	err := w.write(
		message(idDisplay, reqDisplayGetRegistry, appendUint32(nil, idRegistry)),
		message(idDisplay, reqDisplaySync, appendUint32(nil, idGlobalsSync)),
	)
	if err != nil {
		return err
	}

	var seat, notifier *global
	for done := false; !done; {
		h, body, err := w.next()
		if err != nil {
			return err
		}
		switch {
		case h.Object == idRegistry && h.Opcode == evRegistryGlobal:
			g, err := decodeGlobal(body)
			if err != nil {
				return err
			}
			switch {
			case g.Interface == seatInterface && seat == nil:
				seat = &g
			case g.Interface == notifierInterface:
				notifier = &g
			}
		case h.Object == idGlobalsSync && h.Opcode == evCallbackDone:
			done = true
		}
	}
	if notifier == nil || notifier.Version < notifierVersion {
		return ErrUnsupported
	}
	if seat == nil {
		return errors.New("idle: compositor advertises no wl_seat")
	}

	err = w.write(
		message(idRegistry, reqRegistryBind, bindArgs(seat.Name, seatInterface, seatVersion, idSeat)),
		message(idRegistry, reqRegistryBind, bindArgs(notifier.Name, notifierInterface, notifierVersion, idNotifier)),
		message(idNotifier, reqGetInputIdleNotification,
			appendUint32(appendUint32(appendUint32(nil, idNotification), timeoutMS), idSeat)),
		message(idDisplay, reqDisplaySync, appendUint32(nil, idSetupSync)),
	)
	if err != nil {
		return err
	}

	// Started must come first, so transitions that beat the sync's done
	// wait for it.
	started := false
	var early []Kind
	for {
		h, _, err := w.next()
		if err != nil {
			return err
		}
		var kind Kind
		switch {
		case h.Object == idSetupSync && h.Opcode == evCallbackDone:
			started = true
			for _, k := range append([]Kind{Started}, early...) {
				if err := w.emit(k); err != nil {
					return err
				}
			}
			early = nil
			continue
		case h.Object == idNotification && h.Opcode == evNotificationIdled:
			kind = Idled
		case h.Object == idNotification && h.Opcode == evNotificationResumed:
			kind = Resumed
		default:
			continue // seat events, delete_id, anything unknown
		}
		if !started {
			early = append(early, kind)
			continue
		}
		if err := w.emit(kind); err != nil {
			return err
		}
	}
}

// bindArgs encodes wl_registry.bind's arguments; its untyped new_id spells
// out the interface and version.
func bindArgs(name uint32, iface string, version, id uint32) []byte {
	b := appendString(appendUint32(nil, name), iface)
	return appendUint32(appendUint32(b, version), id)
}

// write sends messages in a single write.
func (w *watcher) write(msgs ...[]byte) error {
	var b []byte
	for _, m := range msgs {
		b = append(b, m...)
	}
	if _, err := w.conn.Write(b); err != nil {
		return fmt.Errorf("idle: write: %w", err)
	}
	return nil
}

// next returns the next event, turning wl_display.error into an error.
func (w *watcher) next() (header, []byte, error) {
	h, body, err := w.r.readMessage()
	if err != nil {
		return h, nil, fmt.Errorf("idle: read: %w", err)
	}
	if h.Object == idDisplay && h.Opcode == evDisplayError {
		e, err := decodeDisplayError(body)
		if err != nil {
			return h, nil, err
		}
		return h, nil, fmt.Errorf("wl_display error: object %d, code %d: %s", e.Object, e.Code, e.Message)
	}
	return h, body, nil
}

func (w *watcher) emit(k Kind) error {
	select {
	case w.out <- Event{Kind: k, At: time.Now()}:
		return nil
	case <-w.ctx.Done():
		return w.ctx.Err()
	}
}
