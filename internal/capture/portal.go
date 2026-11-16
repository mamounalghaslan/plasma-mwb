// internal/capture/portal.go
package capture

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	portalName = "org.freedesktop.portal.Desktop"
	portalPath = "/org/freedesktop/portal/desktop"

	ifaceCapture = "org.freedesktop.portal.InputCapture"
	ifaceRequest = "org.freedesktop.portal.Request"
	ifaceSession = "org.freedesktop.portal.Session"

	// capKeyboard and capPointer are the InputCapture capability bits. This
	// client always asks for both: a barrier crossing that grabbed only the
	// pointer would leave typing on the wrong machine.
	capKeyboard uint32 = 1
	capPointer  uint32 = 2

	// persistUntilRevoked asks the portal for a restore token that stays valid
	// until the user revokes it, so the consent dialog appears once.
	persistUntilRevoked uint32 = 2

	// tokenPrefix namespaces the handle tokens this package generates, so they
	// cannot collide with those of another library sharing the connection.
	tokenPrefix = "plasma_mwb"

	closeTimeout = 3 * time.Second

	// sigBuffer is the capacity of the channel godbus delivers into. godbus
	// never blocks on it, but once it is full godbus hands each further signal
	// to its own goroutine, and those race each other, so order is only
	// guaranteed while it has room. reader only parses and queues, so it keeps
	// the channel nearly empty; the size is headroom for a stalled scheduler,
	// far above any real burst of portal signals.
	sigBuffer = 4096
)

// session is the godbus implementation of Session.
//
// Three goroutines cooperate. godbus's own signal goroutine delivers into
// sigIn; reader drains it and does nothing slow, so godbus is never held up;
// pump hands queued session signals to the consumer's channel, and is the only
// place that blocks on a slow consumer.
type session struct {
	bus    *dbus.Conn
	portal dbus.BusObject
	name   string
	sender string // our unique bus name as it appears in request paths

	restoreToken string
	version      uint32 // the portal's InputCapture version
	tokens       atomic.Uint64

	sigIn chan *dbus.Signal

	// mu guards the fields below it.
	mu       sync.Mutex
	handle   dbus.ObjectPath
	matched  bool // a match rule for handle is installed
	waiters  map[dbus.ObjectPath]chan response
	barriers map[uint32]struct{}

	// callMu serializes EISFD and Enable so the "EISFD before Enable, once"
	// rule cannot be raced past. It guards eisDone and enabled.
	callMu  sync.Mutex
	eisDone bool
	enabled bool

	// qmu guards queue. wake is poked when it gains an entry.
	qmu   sync.Mutex
	queue []Signal
	wake  chan struct{}
	out   chan Signal

	closing   chan struct{} // closed when shutdown begins; fails new calls
	done      chan struct{} // closed to stop reader and pump
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

type response struct {
	code    uint32
	results map[string]dbus.Variant
}

var _ Session = (*session)(nil)

// Open connects to the InputCapture portal on bus, creates a session and asks
// for pointer and keyboard capture, persisting the consent.
//
// On portals reporting version 2 this is CreateSession2 followed by Start,
// which is where the consent dialog appears unless o.RestoreToken is still
// valid. Version 1 portals (Plasma 6.1 to 6.6) only have the deprecated
// CreateSession, which has no tokens, so the session starts without one.
func Open(ctx context.Context, bus *dbus.Conn, o Options) (Session, error) {
	names := bus.Names()
	if len(names) == 0 {
		return nil, errors.New("capture: bus connection has no unique name")
	}
	name := o.ClientName
	if name == "" {
		name = "plasma-mwb"
	}

	s := &session{
		bus:      bus,
		portal:   bus.Object(portalName, portalPath),
		name:     name,
		sender:   strings.ReplaceAll(strings.TrimPrefix(names[0], ":"), ".", "_"),
		sigIn:    make(chan *dbus.Signal, sigBuffer),
		waiters:  make(map[dbus.ObjectPath]chan response),
		barriers: make(map[uint32]struct{}),
		wake:     make(chan struct{}, 1),
		out:      make(chan Signal),
		closing:  make(chan struct{}),
		done:     make(chan struct{}),
	}
	bus.Signal(s.sigIn)
	s.wg.Add(2)
	go s.reader()
	go s.pump()

	if err := s.create(ctx, o.RestoreToken); err != nil {
		_ = s.shutdown(true)
		return nil, err
	}
	slog.Debug("input capture session open", "client", s.name, "handle", s.handle)
	return s, nil
}

func (s *session) create(ctx context.Context, restoreToken string) error {
	var version uint32
	var v dbus.Variant
	err := s.bus.Object(portalName, portalPath).CallWithContext(ctx,
		"org.freedesktop.DBus.Properties.Get", 0, ifaceCapture, "version").Store(&v)
	if err != nil {
		if portalMissing(err) {
			return fmt.Errorf("%w: %w", ErrPortalUnavailable, err)
		}
		return fmt.Errorf("capture: read the InputCapture portal version: %w", err)
	}
	version, _ = v.Value().(uint32)
	if version == 0 {
		return fmt.Errorf("%w: it reports version %v", ErrPortalUnavailable, v.Value())
	}
	s.version = version

	if version < 2 {
		return s.createV1(ctx)
	}

	// CreateSession2 replies directly; it does not use a Request object.
	var results map[string]dbus.Variant
	opts := map[string]dbus.Variant{
		"session_handle_token": dbus.MakeVariant(s.token()),
	}
	if err := s.portal.CallWithContext(ctx, ifaceCapture+".CreateSession2", 0, opts).Store(&results); err != nil {
		return fmt.Errorf("capture: CreateSession2: %w", err)
	}
	if err := s.adopt(results); err != nil {
		return fmt.Errorf("capture: CreateSession2: %w", err)
	}

	startOpts := map[string]dbus.Variant{
		"capabilities": dbus.MakeVariant(capKeyboard | capPointer),
		"persist_mode": dbus.MakeVariant(persistUntilRevoked),
	}
	if restoreToken != "" {
		startOpts["restore_token"] = dbus.MakeVariant(restoreToken)
	}
	res, err := s.request(ctx, "Start", startOpts, func(opts map[string]dbus.Variant) []any {
		return []any{s.sessionHandle(), "", opts}
	})
	if err != nil {
		return err
	}
	if t, ok := res["restore_token"].Value().(string); ok {
		s.restoreToken = t
	}
	return nil
}

// portalMissing reports whether err, from reading the InputCapture version,
// means there is no InputCapture portal to talk to, as opposed to one that
// failed. Nobody owns the portal name; or the portal has no InputCapture
// interface, which GDBus (xdg-desktop-portal) reports as InvalidArgs "No such
// interface" and other implementations as an unknown interface, object or
// property.
func portalMissing(err error) bool {
	var derr dbus.Error
	if !errors.As(err, &derr) {
		return false
	}
	switch derr.Name {
	case "org.freedesktop.DBus.Error.ServiceUnknown",
		"org.freedesktop.DBus.Error.NameHasNoOwner",
		"org.freedesktop.DBus.Error.UnknownObject",
		"org.freedesktop.DBus.Error.UnknownInterface",
		"org.freedesktop.DBus.Error.UnknownMethod",
		"org.freedesktop.DBus.Error.UnknownProperty",
		"org.freedesktop.DBus.Error.InvalidArgs",
		"org.freedesktop.DBus.Properties.Error.InterfaceNotFound",
		"org.freedesktop.DBus.Properties.Error.PropertyNotFound":
		return true
	}
	return false
}

// createV1 is the version 1 flow: one Request-pattern call that returns an
// already-started session. The version 1 portal knows no persist_mode or
// restore_token, so only the capabilities are sent.
func (s *session) createV1(ctx context.Context) error {
	opts := map[string]dbus.Variant{
		"session_handle_token": dbus.MakeVariant(s.token()),
		"capabilities":         dbus.MakeVariant(capKeyboard | capPointer),
	}
	res, err := s.request(ctx, "CreateSession", opts, func(opts map[string]dbus.Variant) []any {
		return []any{"", opts}
	})
	if err != nil {
		return err
	}
	if err := s.adopt(res); err != nil {
		return fmt.Errorf("capture: CreateSession: %w", err)
	}
	return nil
}

// adopt records the session handle from a creation reply and starts listening
// to signals on it.
func (s *session) adopt(results map[string]dbus.Variant) error {
	var h dbus.ObjectPath
	switch v := results["session_handle"].Value().(type) {
	case dbus.ObjectPath:
		h = v
	case string: // version 1 backends have been seen returning an 's'
		h = dbus.ObjectPath(v)
	}
	if !h.IsValid() || h == "" {
		return errors.New("reply carries no valid session_handle")
	}
	s.mu.Lock()
	s.handle = h
	s.mu.Unlock()
	// InputCapture signals are emitted on the portal object and name the
	// session in their first argument; Session.Closed is emitted on the
	// session object itself.
	if err := s.bus.AddMatchSignal(captureMatch()...); err != nil {
		return fmt.Errorf("subscribe to session signals: %w", err)
	}
	s.mu.Lock()
	s.matched = true
	s.mu.Unlock()
	if err := s.bus.AddMatchSignal(closedMatch(h)...); err != nil {
		return fmt.Errorf("subscribe to session signals: %w", err)
	}
	return nil
}

func captureMatch() []dbus.MatchOption {
	return []dbus.MatchOption{
		dbus.WithMatchObjectPath(portalPath),
		dbus.WithMatchInterface(ifaceCapture),
	}
}

func closedMatch(h dbus.ObjectPath) []dbus.MatchOption {
	return []dbus.MatchOption{
		dbus.WithMatchObjectPath(h),
		dbus.WithMatchInterface(ifaceSession),
		dbus.WithMatchMember("Closed"),
	}
}

func (s *session) sessionHandle() dbus.ObjectPath {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handle
}

// token returns a fresh string that is valid as an object path element. The
// counter keeps tokens unique within the process and the random suffix keeps
// them unguessable, as the Request documentation asks.
func (s *session) token() string {
	var r [8]byte
	if _, err := rand.Read(r[:]); err != nil {
		// crypto/rand does not fail on Linux; the counter alone still keeps
		// tokens unique.
		r = [8]byte{}
	}
	return fmt.Sprintf("%s_%d_%s", tokenPrefix, s.tokens.Add(1), hex.EncodeToString(r[:]))
}

func (s *session) RestoreToken() string { return s.restoreToken }

// Version implements Session.
func (s *session) Version() uint32 { return s.version }

func (s *session) Signals() <-chan Signal { return s.out }

func (s *session) isClosed() bool {
	select {
	case <-s.closing:
		return true
	default:
		return false
	}
}

// request runs a portal method that answers through a Request object.
//
// The Response signal can arrive before the method's own reply, so the match
// rule for the predicted request path is installed first. opts gains the
// handle_token; args builds the call's arguments around it.
func (s *session) request(ctx context.Context, method string, opts map[string]dbus.Variant, args func(map[string]dbus.Variant) []any) (map[string]dbus.Variant, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	token := s.token()
	opts["handle_token"] = dbus.MakeVariant(token)
	want := dbus.ObjectPath(fmt.Sprintf("%s/request/%s/%s", portalPath, s.sender, token))

	ch := make(chan response, 1)
	var watching []dbus.ObjectPath
	watch := func(p dbus.ObjectPath) error {
		s.mu.Lock()
		s.waiters[p] = ch
		s.mu.Unlock()
		watching = append(watching, p)
		return s.bus.AddMatchSignalContext(ctx,
			dbus.WithMatchObjectPath(p),
			dbus.WithMatchInterface(ifaceRequest),
			dbus.WithMatchMember("Response"))
	}
	defer func() {
		for _, p := range watching {
			s.mu.Lock()
			delete(s.waiters, p)
			s.mu.Unlock()
			_ = s.bus.RemoveMatchSignal(
				dbus.WithMatchObjectPath(p),
				dbus.WithMatchInterface(ifaceRequest),
				dbus.WithMatchMember("Response"))
		}
	}()
	if err := watch(want); err != nil {
		return nil, fmt.Errorf("capture: %s: subscribe to response: %w", method, err)
	}

	var handle dbus.ObjectPath
	if err := s.portal.CallWithContext(ctx, ifaceCapture+"."+method, 0, args(opts)...).Store(&handle); err != nil {
		return nil, fmt.Errorf("capture: %s: %w", method, err)
	}
	if handle != want {
		// xdg-desktop-portal before 0.9 does not honour handle_token. Follow
		// the handle it returned instead.
		if err := watch(handle); err != nil {
			return nil, fmt.Errorf("capture: %s: subscribe to response: %w", method, err)
		}
	}

	select {
	case r := <-ch:
		switch r.code {
		case 0:
			return r.results, nil
		case 1:
			return nil, fmt.Errorf("capture: %s: %w", method, ErrConsentDenied)
		default:
			return nil, fmt.Errorf("capture: %s: request ended by the portal (response %d)", method, r.code)
		}
	case <-ctx.Done():
		// Tell the portal to drop the dialog; nobody is waiting for it now.
		s.bus.Object(portalName, handle).Call(ifaceRequest+".Close", dbus.FlagNoReplyExpected)
		return nil, fmt.Errorf("capture: %s: %w", method, ctx.Err())
	case <-s.closing:
		return nil, ErrClosed
	}
}

// call runs a portal method that replies directly.
func (s *session) call(ctx context.Context, method string, args ...any) *dbus.Call {
	c := s.portal.CallWithContext(ctx, ifaceCapture+"."+method, 0, args...)
	if c.Err != nil {
		c.Err = fmt.Errorf("capture: %s: %w", method, c.Err)
	}
	return c
}

func (s *session) EISFD(ctx context.Context) (int, error) {
	if s.isClosed() {
		return -1, ErrClosed
	}
	s.callMu.Lock()
	defer s.callMu.Unlock()
	if s.enabled {
		return -1, errors.New("capture: EISFD must be called before Enable")
	}
	if s.eisDone {
		return -1, errors.New("capture: EISFD already called; the portal allows one ConnectToEIS per session")
	}

	var fd dbus.UnixFD
	c := s.call(ctx, "ConnectToEIS", s.sessionHandle(), map[string]dbus.Variant{})
	if c.Err != nil {
		return -1, c.Err
	}
	if err := c.Store(&fd); err != nil {
		return -1, fmt.Errorf("capture: ConnectToEIS: decode reply: %w", err)
	}
	s.eisDone = true

	// godbus leaves the received fd open for us. Hand the caller a duplicate
	// that nothing else references and close the original, so ownership is
	// unambiguous.
	dup, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_DUPFD_CLOEXEC, 0)
	_ = syscall.Close(int(fd))
	if errno != 0 {
		return -1, fmt.Errorf("capture: duplicate eis fd: %w", errno)
	}
	return int(dup), nil
}

func (s *session) Zones(ctx context.Context) ([]Zone, uint32, error) {
	res, err := s.request(ctx, "GetZones", map[string]dbus.Variant{}, func(opts map[string]dbus.Variant) []any {
		return []any{s.sessionHandle(), opts}
	})
	if err != nil {
		return nil, 0, err
	}
	var zones []Zone
	if v, ok := res["zones"]; ok {
		if err := v.Store(&zones); err != nil {
			return nil, 0, fmt.Errorf("capture: GetZones: decode zones: %w", err)
		}
	}
	zoneSet, ok := res["zone_set"].Value().(uint32)
	if !ok {
		return nil, 0, errors.New("capture: GetZones: reply carries no zone_set")
	}
	return zones, zoneSet, nil
}

// barrierPosition is the (iiii) a barrier's position is sent as. godbus
// encodes an exported-field struct as a D-Bus struct.
type barrierPosition struct{ X1, Y1, X2, Y2 int32 }

func (s *session) SetBarriers(ctx context.Context, zoneSet uint32, bs ...Barrier) ([]uint32, error) {
	// A non-nil slice keeps the signature aa{sv} even with no barriers, which
	// is how the portal is told to remove them all.
	list := make([]map[string]dbus.Variant, 0, len(bs))
	for _, b := range bs {
		if b.ID == 0 {
			return nil, errors.New("capture: SetBarriers: barrier id 0 is reserved")
		}
		list = append(list, map[string]dbus.Variant{
			"barrier_id": dbus.MakeVariant(b.ID),
			"position":   dbus.MakeVariant(barrierPosition{b.X1, b.Y1, b.X2, b.Y2}),
		})
	}
	res, err := s.request(ctx, "SetPointerBarriers", map[string]dbus.Variant{}, func(opts map[string]dbus.Variant) []any {
		return []any{s.sessionHandle(), opts, list, zoneSet}
	})
	if err != nil {
		return nil, err
	}
	var failed []uint32
	if v, ok := res["failed_barriers"]; ok {
		if err := v.Store(&failed); err != nil {
			return nil, fmt.Errorf("capture: SetPointerBarriers: decode failed_barriers: %w", err)
		}
	}

	rejected := make(map[uint32]bool, len(failed))
	for _, id := range failed {
		rejected[id] = true
	}
	s.mu.Lock()
	s.barriers = make(map[uint32]struct{}, len(bs))
	for _, b := range bs {
		if !rejected[b.ID] {
			s.barriers[b.ID] = struct{}{}
		}
	}
	s.mu.Unlock()
	return failed, nil
}

func (s *session) Enable(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}
	s.callMu.Lock()
	defer s.callMu.Unlock()
	if err := s.call(ctx, "Enable", s.sessionHandle(), map[string]dbus.Variant{}).Err; err != nil {
		return err
	}
	s.enabled = true
	return nil
}

func (s *session) Disable(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}
	return s.call(ctx, "Disable", s.sessionHandle(), map[string]dbus.Variant{}).Err
}

type cursorPosition struct{ X, Y float64 }

func (s *session) Release(ctx context.Context, activationID uint32, x, y float64) error {
	if s.isClosed() {
		return ErrClosed
	}
	opts := map[string]dbus.Variant{
		"activation_id":   dbus.MakeVariant(activationID),
		"cursor_position": dbus.MakeVariant(cursorPosition{x, y}),
	}
	return s.call(ctx, "Release", s.sessionHandle(), opts).Err
}

// Close ends the session. The first call asks the portal to close it, removes
// the signal subscriptions and closes the Signals channel; later calls, and
// calls racing the first, wait for that to finish and return its result.
func (s *session) Close() error { return s.shutdown(true) }

// shutdown tears everything down exactly once. callClose is false when the
// portal already closed the session, which makes Session.Close pointless.
func (s *session) shutdown(callClose bool) error {
	s.closeOnce.Do(func() {
		close(s.closing)

		s.mu.Lock()
		h, matched := s.handle, s.matched
		s.mu.Unlock()
		if h != "" && callClose {
			ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
			err := s.bus.Object(portalName, h).CallWithContext(ctx, ifaceSession+".Close", 0).Err
			cancel()
			if err != nil {
				s.closeErr = fmt.Errorf("capture: close session: %w", err)
			}
		}
		if matched {
			_ = s.bus.RemoveMatchSignal(captureMatch()...)
			_ = s.bus.RemoveMatchSignal(closedMatch(h)...)
		}

		// Unregister before stopping the reader, so nothing is left sending
		// into a channel nobody drains.
		s.bus.RemoveSignal(s.sigIn)
		close(s.done)
		s.wg.Wait()
	})
	return s.closeErr
}

// reader routes bus signals. It must stay fast: everything slow happens in
// pump.
func (s *session) reader() {
	defer s.wg.Done()
	for {
		select {
		case sig, ok := <-s.sigIn:
			if !ok {
				// godbus closes the channel when the connection ends. Nothing
				// more can arrive, so the session is over: close Signals
				// rather than leave the consumer waiting forever. shutdown
				// waits for this goroutine, so it cannot run on it.
				go func() { _ = s.shutdown(false) }()
				return
			}
			s.route(sig)
		case <-s.done:
			return
		}
	}
}

func (s *session) route(sig *dbus.Signal) {
	if sig.Name == ifaceRequest+".Response" {
		s.routeResponse(sig)
		return
	}
	handle := s.sessionHandle()
	if sig.Name == ifaceSession+".Closed" {
		if sig.Path == handle {
			slog.Debug("portal closed the input capture session", "client", s.name)
			// shutdown waits for this goroutine, so it cannot run on it.
			go func() { _ = s.shutdown(false) }()
		}
		return
	}
	if sig.Path != portalPath || len(sig.Body) < 2 {
		return
	}
	// The portal object carries every session's signals; keep only ours.
	if h, _ := sig.Body[0].(dbus.ObjectPath); h != handle {
		return
	}

	switch sig.Name {
	case ifaceCapture + ".Activated":
		opts := options(sig)
		act, bar := u32(opts, "activation_id"), u32(opts, "barrier_id")
		if _, has := opts["barrier_id"]; has {
			s.mu.Lock()
			bar, act = correctBarrier(s.barriers, bar, act)
			s.mu.Unlock()
		}
		// With no barrier_id the capture was not triggered by a barrier, so
		// there is nothing to correct and BarrierID stays 0.
		x, y := pair(opts, "cursor_position")
		s.push(Signal{Kind: Activated, ActivationID: act, BarrierID: bar, X: x, Y: y})
	case ifaceCapture + ".Deactivated":
		s.push(Signal{Kind: Deactivated, ActivationID: u32(options(sig), "activation_id")})
	case ifaceCapture + ".Disabled":
		s.push(Signal{Kind: Disabled})
	case ifaceCapture + ".ZonesChanged":
		s.push(Signal{Kind: ZonesChanged, ZoneSet: u32(options(sig), "zone_set")})
	}
}

func (s *session) routeResponse(sig *dbus.Signal) {
	s.mu.Lock()
	ch := s.waiters[sig.Path]
	s.mu.Unlock()
	if ch == nil || len(sig.Body) < 2 {
		return
	}
	code, ok1 := sig.Body[0].(uint32)
	results, ok2 := sig.Body[1].(map[string]dbus.Variant)
	if !ok1 || !ok2 {
		slog.Warn("malformed portal response", "client", s.name, "path", sig.Path)
		return
	}
	select {
	case ch <- response{code, results}:
	default: // a request gets one Response; a repeat is ignored
	}
}

// push queues sig for the consumer without ever blocking the bus.
//
// The queue is unbounded on purpose. Activated, Deactivated and Disabled are
// what the daemon's state machine runs on, so dropping one is a bug, and
// blocking the bus goroutine would stall every other client of this
// connection. They are rare, user-driven events, so the queue stays tiny. The
// one signal that can repeat in a burst, ZonesChanged, is collapsed into the
// previous one when that is still waiting: only the latest zone_set matters,
// since it tells the consumer to re-fetch.
func (s *session) push(sig Signal) {
	s.qmu.Lock()
	if n := len(s.queue); sig.Kind == ZonesChanged && n > 0 && s.queue[n-1].Kind == ZonesChanged {
		s.queue[n-1] = sig
	} else {
		s.queue = append(s.queue, sig)
	}
	s.qmu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// pump delivers queued signals in order and closes the output channel when the
// session ends.
func (s *session) pump() {
	defer s.wg.Done()
	defer close(s.out)
	for {
		s.qmu.Lock()
		var sig Signal
		have := len(s.queue) > 0
		if have {
			sig = s.queue[0]
			s.queue[0] = Signal{}
			s.queue = s.queue[1:]
		}
		s.qmu.Unlock()

		if have {
			select {
			case s.out <- sig:
			case <-s.done:
				return
			}
			continue
		}
		select {
		case <-s.wake:
		case <-s.done:
			return
		}
	}
}

// correctBarrier repairs the ids of an Activated signal that carried a
// barrier_id, using the barriers we placed.
//
// KWin 6.7.0 sent the two ids swapped, and the spec lets a compositor report
// barrier 0 when it cannot tell which barrier fired. So: trust barrier when it
// is one of ours; else if barrier is non-zero and activation is one of ours,
// the ids were swapped (a swapped slot holds a real activation id, never 0;
// treating 0 as swapped would hand the compositor a wrong activation id
// whenever it happens to equal one of our small barrier ids); else, if we
// only ever placed one barrier, it must be that one. The swap heuristic still
// misfires if an activation id equals one of our barrier ids while the
// reported barrier is a stale one, which needs a stale barrier to fire after
// SetBarriers replaced it.
func correctBarrier(ours map[uint32]struct{}, barrier, activation uint32) (uint32, uint32) {
	if _, ok := ours[barrier]; ok {
		return barrier, activation
	}
	if _, ok := ours[activation]; ok && barrier != 0 {
		return activation, barrier
	}
	if len(ours) == 1 {
		for id := range ours {
			return id, activation
		}
	}
	return barrier, activation
}

func options(sig *dbus.Signal) map[string]dbus.Variant {
	m, _ := sig.Body[1].(map[string]dbus.Variant)
	return m
}

func u32(opts map[string]dbus.Variant, key string) uint32 {
	v, _ := opts[key].Value().(uint32)
	return v
}

// pair reads a (dd) option; a missing or malformed one reads as 0, 0.
func pair(opts map[string]dbus.Variant, key string) (x, y float64) {
	f, _ := opts[key].Value().([]any)
	if len(f) != 2 {
		return 0, 0
	}
	x, _ = f[0].(float64)
	y, _ = f[1].(float64)
	return x, y
}
