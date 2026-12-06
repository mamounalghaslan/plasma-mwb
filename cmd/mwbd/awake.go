// cmd/mwbd/awake.go
//
// The awake runner keeps a Windows peer from locking while this machine is in
// use, by sending MWB Awake packets. It sends only while it knows the user is
// here; anything unknown (idle detection down, lock state unread, input not
// yet proven) stops it, so Windows still locks once the user walks away.
//
// One event-loop goroutine owns all state. The idle and lock watchers run in
// goroutines of their own and only hand values to it; connected,
// disconnected and setSettings post closures to it and wait for them.
//
// Sending rule: eligible = enabled, a peer, the screen known to be unlocked,
// and input proven within the threshold (see activity). It is re-evaluated on
// every event, on each awakeInterval tick, and at the next deadline (input
// proven by the probe staying active; the threshold running out). One Awake
// goes out on becoming eligible, then one on each tick while eligible.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/idle"
	"github.com/mamounalghaslan/plasma-mwb/internal/network"
	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

const (
	// awakeInterval is how often Awake is sent while eligible.
	awakeInterval = 30 * time.Second
	// lockPollInterval is how often Plasma's lock timeout is re-read.
	lockPollInterval = 10 * time.Second
)

// The KeepAwakeError messages.
const (
	awakeNoSessionMsg   = "no Wayland session found (WAYLAND_DISPLAY is not set)"
	awakeUnsupportedMsg = "this desktop does not report idle time (needs ext_idle_notifier_v1 version 2)"
	awakeIdleLostMsg    = "lost the connection to the compositor; retrying"
	awakeLockLostMsg    = "cannot read the screen lock state; retrying"
)

// awakeSettings is the keep-awake runner's view of the config.
type awakeSettings struct {
	Enabled, MatchLock bool
	Minutes            int
}

// awakePeer is the live connection Awake goes out on, with this machine's id
// and name as handshaken.
type awakePeer struct {
	conn network.PacketSender
	id   uint32
	name string
}

// awakeDeps is the seam between the runner and the desktop and clock.
type awakeDeps struct {
	// watchIdle dials the compositor and runs idle.Watch with probeTimeout.
	// Both watchers run until ctx is done (then return nil) or they fail,
	// and give up a send on out once ctx is done.
	watchIdle func(ctx context.Context, out chan<- idle.Event) error
	// watchLock sends the current screen lock state, then each change.
	watchLock func(ctx context.Context, out chan<- bool) error
	readLock  func() (localLock, error)
	now       func() time.Time
	newTicker func(d time.Duration) (<-chan time.Time, func())
	after     func(d time.Duration) <-chan time.Time
	// sleep waits d for a watcher retry; false if ctx ended first.
	sleep func(ctx context.Context, d time.Duration) bool
}

// awakeRunner keeps a Windows peer from locking. The fields from settings on
// are owned by the loop goroutine.
type awakeRunner struct {
	store  *state.Store
	deps   awakeDeps
	ctx    context.Context
	cancel context.CancelFunc
	cmds   chan func()
	done   chan struct{} // closed when the loop has returned
	wg     sync.WaitGroup

	settings  awakeSettings
	peer      *awakePeer
	act       activity
	lockKnown bool
	locked    bool
	lockGap   bool // the lock watcher failed since the last known value
	local     localLock
	threshold time.Duration
	idleErr   string
	lockErr   string
	idleUp    bool // idle detection works: Started since the last failure
	eligible  bool
	watch     *awakeWatch

	tick, poll  <-chan time.Time
	deadline    <-chan time.Time
	deadlineAt  time.Time
	readLockErr string // the last readLock error logged
}

// awakeWatch is one enabled period's pair of watchers. Each has its own
// channels, so nothing from a previous period reaches the loop.
type awakeWatch struct {
	cancel context.CancelFunc
	idle   chan idle.Event
	lock   chan bool
	errs   chan awakeWatchErr
	// idleOK and lockOK reset the retry back-off: the watcher worked.
	idleOK, lockOK atomic.Bool
}

type awakeWatchErr struct {
	lock bool // the lock watcher, else the idle watcher
	err  error
}

// newAwakeRunner starts the runner. It runs until ctx ends or shutdown.
func newAwakeRunner(ctx context.Context, store *state.Store, deps awakeDeps, s awakeSettings) *awakeRunner {
	if deps.now == nil {
		deps.now = time.Now
	}
	if deps.after == nil {
		deps.after = time.After
	}
	if deps.newTicker == nil {
		deps.newTicker = func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		}
	}
	if deps.sleep == nil {
		deps.sleep = sleepCtx
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &awakeRunner{
		store: store, deps: deps, ctx: ctx, cancel: cancel,
		cmds: make(chan func()),
		done: make(chan struct{}),
	}
	tick, stopTick := deps.newTicker(awakeInterval)
	poll, stopPoll := deps.newTicker(lockPollInterval)
	r.tick, r.poll = tick, poll
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(r.done)
		defer stopTick()
		defer stopPoll()
		r.run(s)
	}()
	return r
}

// realAwakeDeps is the awakeDeps the daemon runs with: the Wayland idle
// notifier, the ScreenSaver D-Bus service, Plasma's lock settings and the
// real clock.
func realAwakeDeps() awakeDeps {
	return awakeDeps{
		watchIdle: watchWaylandIdle,
		watchLock: watchScreenLock,
		readLock:  func() (localLock, error) { return readLocalLock(lockConfigPath()) },
		now:       time.Now,
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		},
		after: time.After,
		sleep: sleepCtx,
	}
}

// watchWaylandIdle dials the compositor and runs idle.Watch on the
// connection, which it owns and closes.
func watchWaylandIdle(ctx context.Context, out chan<- idle.Event) error {
	path, err := idle.SocketPath()
	if err != nil {
		return err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	return idle.Watch(ctx, conn, probeTimeout, out)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// connected is called once a connection has been adopted.
func (r *awakeRunner) connected(p awakePeer) {
	r.do(func() {
		r.peer = &p
		r.eligible = false // a new peer gets an Awake at once
		r.evaluate()
	})
}

// disconnected is called when the connection has ended. No Awake goes out
// after it returns.
func (r *awakeRunner) disconnected() {
	r.do(func() {
		r.peer = nil
		r.evaluate()
	})
}

// setSettings applies new settings and returns once they are in effect. It
// is safe on a nil runner, which is what --fake mode and a daemon still
// starting up have.
func (r *awakeRunner) setSettings(s awakeSettings) {
	r.do(func() { r.apply(s) })
}

// shutdown stops all goroutines and returns once they have exited. It is
// safe on a nil runner and more than once.
func (r *awakeRunner) shutdown() {
	if r == nil {
		return
	}
	r.cancel()
	r.wg.Wait()
}

// do runs fn on the loop and waits for it; after shutdown it does nothing.
func (r *awakeRunner) do(fn func()) {
	if r == nil {
		return
	}
	ran := make(chan struct{})
	select {
	case r.cmds <- func() { fn(); close(ran) }:
		<-ran
	case <-r.done:
	}
}

func (r *awakeRunner) run(s awakeSettings) {
	defer func() {
		r.stopWatch()
		r.eligible = false
		r.publish()
	}()
	r.readLocalLock()
	r.apply(s)
	for {
		var (
			idleC <-chan idle.Event
			lockC <-chan bool
			errC  <-chan awakeWatchErr
		)
		if r.watch != nil {
			idleC, lockC, errC = r.watch.idle, r.watch.lock, r.watch.errs
		}
		select {
		case <-r.ctx.Done():
			return
		case fn := <-r.cmds:
			// A command sees the state as of now: handle any timer
			// that is already due first.
			r.catchUp()
			fn()
		case <-r.tick:
			r.onTick()
		case <-r.poll:
			r.onPoll()
		case <-r.deadline:
			r.onDeadline()
		case ev := <-idleC:
			r.onIdle(ev)
		case v := <-lockC:
			r.onLock(v)
		case e := <-errC:
			r.onWatchErr(e)
		}
	}
}

func (r *awakeRunner) catchUp() {
	for {
		select {
		case <-r.tick:
			r.onTick()
		case <-r.poll:
			r.onPoll()
		case <-r.deadline:
			r.onDeadline()
		default:
			return
		}
	}
}

// drainIdle handles the idle events that are already waiting. A timer and an
// event that are both ready are picked in random order by select, and a
// deadline that ran first would judge activity without an event that
// happened before it: the one case where that could send an unproven Awake.
func (r *awakeRunner) drainIdle() {
	for r.watch != nil {
		select {
		case ev := <-r.watch.idle:
			r.onIdle(ev)
		default:
			return
		}
	}
}

func (r *awakeRunner) onTick() {
	r.drainIdle()
	was := r.eligible
	r.evaluate() // sends on becoming eligible
	if was && r.eligible {
		r.send()
	}
}

func (r *awakeRunner) onPoll() {
	r.readLocalLock()
	r.updateThreshold()
	r.evaluate()
}

func (r *awakeRunner) onDeadline() {
	r.drainIdle()
	r.deadline = nil
	r.deadlineAt = time.Time{}
	r.evaluate()
}

func (r *awakeRunner) onIdle(ev idle.Event) {
	switch ev.Kind {
	case idle.Started:
		r.act.started(ev.At)
		r.watch.idleOK.Store(true)
		r.idleErr = ""
		if !r.idleUp {
			slog.Info("keep awake: idle detection available")
			r.idleUp = true
		}
	case idle.Idled:
		slog.Debug("keep awake: input", "event", ev.Kind)
		r.act.idled(ev.At)
	case idle.Resumed:
		slog.Debug("keep awake: input", "event", ev.Kind)
		r.act.resumed(ev.At)
	}
	r.evaluate()
}

func (r *awakeRunner) onLock(locked bool) {
	if !locked && (r.locked || r.lockGap) {
		// Input before an unlock (the password) proves nothing. After
		// a gap in the lock state the screen may have been locked.
		r.act.unlocked(r.deps.now())
	}
	if r.lockErr != "" {
		slog.Info("keep awake: screen lock state available")
	}
	r.locked, r.lockKnown, r.lockGap = locked, true, false
	r.lockErr = ""
	r.watch.lockOK.Store(true)
	r.evaluate()
}

func (r *awakeRunner) onWatchErr(e awakeWatchErr) {
	if e.lock {
		r.lockKnown, r.locked, r.lockGap = false, false, true
		if r.lockErr == "" {
			slog.Info("keep awake: screen lock state lost", "err", e.err)
		}
		r.lockErr = awakeLockLostMsg
		slog.Debug("keep awake: lock watcher failed", "err", e.err)
	} else {
		r.act.lost()
		msg := idleErrorMessage(e.err)
		if msg != r.idleErr {
			// Once per transition, not per retry.
			slog.Info("keep awake: idle detection lost", "reason", msg, "err", e.err)
		}
		r.idleErr, r.idleUp = msg, false
		slog.Debug("keep awake: idle watcher failed", "err", e.err)
	}
	r.evaluate()
}

// idleErrorMessage is the KeepAwakeError for a failed idle watcher.
func idleErrorMessage(err error) string {
	switch {
	case errors.Is(err, idle.ErrNoSession):
		return awakeNoSessionMsg
	case errors.Is(err, idle.ErrUnsupported):
		return awakeUnsupportedMsg
	}
	return awakeIdleLostMsg
}

// apply takes new settings: starts or stops the watchers on a change of
// Enabled, and re-evaluates with the new threshold.
func (r *awakeRunner) apply(s awakeSettings) {
	was := r.settings.Enabled
	r.settings = s
	switch {
	case s.Enabled && (!was || r.watch == nil):
		slog.Info("keep awake: on")
		r.startWatch()
	case !s.Enabled && was:
		slog.Info("keep awake: off")
		r.stopWatch()
	}
	if !s.Enabled {
		r.act.lost()
		r.lockKnown, r.locked, r.lockGap = false, false, false
		r.idleErr, r.lockErr, r.idleUp = "", "", false
	}
	r.updateThreshold()
	r.evaluate()
}

func (r *awakeRunner) startWatch() {
	ctx, cancel := context.WithCancel(r.ctx)
	w := &awakeWatch{
		cancel: cancel,
		idle:   make(chan idle.Event),
		lock:   make(chan bool),
		errs:   make(chan awakeWatchErr),
	}
	r.watch = w
	r.wg.Add(2)
	go r.supervise(ctx, w, false, &w.idleOK, func(ctx context.Context) error {
		return r.deps.watchIdle(ctx, w.idle)
	})
	go r.supervise(ctx, w, true, &w.lockOK, func(ctx context.Context) error {
		return r.deps.watchLock(ctx, w.lock)
	})
}

// stopWatch cancels the watchers. It does not wait: their sends give up on
// the cancelled context, and shutdown waits for them.
func (r *awakeRunner) stopWatch() {
	if r.watch == nil {
		return
	}
	r.watch.cancel()
	r.watch = nil
}

// supervise runs one watcher until ctx ends, restarting it after an error
// with a growing back-off that starts over once the watcher has worked.
func (r *awakeRunner) supervise(ctx context.Context, w *awakeWatch, lock bool, ok *atomic.Bool, watch func(context.Context) error) {
	defer r.wg.Done()
	for n := 0; ; n++ {
		err := watch(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("watcher stopped")
		}
		if ok.Swap(false) {
			n = 0
		}
		select {
		case w.errs <- awakeWatchErr{lock: lock, err: err}:
		case <-ctx.Done():
			return
		}
		if !r.deps.sleep(ctx, retryDelay(n)) {
			return
		}
	}
}

func (r *awakeRunner) readLocalLock() {
	l, err := r.deps.readLock()
	if err != nil {
		if msg := err.Error(); msg != r.readLockErr {
			slog.Warn("keep awake: cannot read the screen lock timeout", "err", err)
			r.readLockErr = msg
		}
		return // keep the last value read
	}
	r.readLockErr = ""
	r.local = l
	r.store.Update(func(s *state.Snapshot) { s.LocalLockMinutes = l.published() })
}

// updateThreshold recomputes the idle threshold, logging a change while the
// feature is on.
func (r *awakeRunner) updateThreshold() {
	t := awakeThreshold(r.settings.Minutes, r.settings.MatchLock, r.local)
	if t != r.threshold && r.settings.Enabled {
		slog.Info("keep awake: idle threshold", "threshold", t, "match_lock", r.settings.MatchLock)
	}
	r.threshold = t
}

// evaluate applies the sending rule: sends on becoming eligible, publishes
// the result and arms the next deadline.
func (r *awakeRunner) evaluate() {
	now := r.deps.now()
	last, ok := r.act.lastInput(now)
	eligible := r.settings.Enabled && r.peer != nil && r.lockKnown && !r.locked &&
		ok && now.Sub(last) < r.threshold
	was := r.eligible
	r.eligible = eligible
	if eligible && !was {
		r.send()
	}
	r.publish()
	r.armDeadline(now)
}

func (r *awakeRunner) send() {
	if err := network.SendAwake(r.peer.conn, r.peer.id, r.peer.name); err != nil {
		// The connection is going down; the receive loop reports it.
		slog.Debug("keep awake: Awake send failed", "err", err)
		return
	}
	slog.Debug("keep awake: Awake sent")
}

func (r *awakeRunner) publish() {
	msg := r.idleErr
	if msg == "" {
		msg = r.lockErr
	}
	r.store.Update(func(s *state.Snapshot) {
		s.KeepingAwake = r.eligible
		s.KeepAwakeError = msg
	})
}

// armDeadline sets the timer for the next moment the rule can change without
// an event: input proven by the probe staying active, or the threshold
// running out while eligible. A timer already set no later is kept; firing
// early only re-evaluates.
func (r *awakeRunner) armDeadline(now time.Time) {
	var next time.Time
	if t, ok := proofDue(&r.act, now); ok {
		next = t
	}
	if r.eligible {
		if last, ok := r.act.lastInput(now); ok {
			if t := last.Add(r.threshold); next.IsZero() || t.Before(next) {
				next = t
			}
		}
	}
	if next.IsZero() {
		r.deadline, r.deadlineAt = nil, time.Time{}
		return
	}
	if r.deadline != nil && !r.deadlineAt.After(next) {
		return
	}
	r.deadline, r.deadlineAt = r.deps.after(next.Sub(now)), next
}

// proofDue is when a still-active probe will prove input, if that is
// pending.
func proofDue(a *activity, now time.Time) (time.Time, bool) {
	if !a.watching || a.proven || a.idle || a.idledSince {
		return time.Time{}, false
	}
	at := a.proofPoint.Add(probeTimeout + proofSlack)
	if !at.After(now) {
		return time.Time{}, false
	}
	return at, true
}
