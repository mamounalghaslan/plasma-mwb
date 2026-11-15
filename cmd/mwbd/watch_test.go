// cmd/mwbd/watch_test.go
package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/display"
	"github.com/mamounalghaslan/plasma-mwb/internal/input"
)

// recordingSink captures the mappers watchDisplays publishes.
type recordingSink struct {
	mu   sync.Mutex
	got  []input.Mapper
	seen chan struct{}
}

func newRecordingSink() *recordingSink {
	return &recordingSink{seen: make(chan struct{}, 64)}
}

func (r *recordingSink) SetMapper(m input.Mapper) {
	r.mu.Lock()
	r.got = append(r.got, m)
	r.mu.Unlock()
	select {
	case r.seen <- struct{}{}:
	default:
	}
}

func (r *recordingSink) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

func (r *recordingSink) last() input.Mapper {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.got[len(r.got)-1]
}

// waitForPublish blocks until the sink has received at least one mapper, or the
// test times out. The timeout is enormous next to the tick interval callers
// use, so only a genuinely stalled watcher fails here.
func waitForPublish(t *testing.T, r *recordingSink) {
	t.Helper()
	select {
	case <-r.seen:
	case <-time.After(5 * time.Second):
		t.Fatal("watchDisplays never published a mapper")
	}
}

var (
	oneScreen = input.NewMapper(
		display.Rect{X: 0, Y: 0, W: 1920, H: 1200},
		display.Rect{X: 0, Y: 0, W: 1920, H: 1200})
	twoScreens = input.NewMapper(
		display.Rect{X: 0, Y: 0, W: 5760, H: 1200},
		display.Rect{X: 0, Y: 0, W: 5760, H: 1200})
)

// TestWatchDisplaysRepublishesOnChange is the Task 11 hotplug finding: the
// daemon only re-detected displays on a connect attempt, so plugging in the G9
// during a stable connection was never noticed. It has to notice while the
// connection stays up.
func TestWatchDisplaysRepublishesOnChange(t *testing.T) {
	sink := newRecordingSink()

	var calls int
	var mu sync.Mutex
	detect := func(context.Context) (input.Mapper, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls < 3 {
			return oneScreen, nil
		}
		return twoScreens, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchDisplays(ctx, sink, detect, time.Millisecond, oneScreen)

	waitForPublish(t, sink)
	if got := sink.last(); got != twoScreens {
		t.Errorf("published %+v, want the two-screen layout %+v", got, twoScreens)
	}
}

// TestWatchDisplaysIgnoresUnchangedLayout asserts the watcher is quiet when
// nothing moves. Republishing an identical mapper every tick would write to the
// handler continuously for no reason.
func TestWatchDisplaysIgnoresUnchangedLayout(t *testing.T) {
	sink := newRecordingSink()
	detect := func(context.Context) (input.Mapper, error) { return oneScreen, nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchDisplays(ctx, sink, detect, time.Millisecond, oneScreen)

	time.Sleep(100 * time.Millisecond)
	if got := sink.count(); got != 0 {
		t.Errorf("published %d times for an unchanged layout, want 0", got)
	}
}

// TestWatchDisplaysSurvivesDetectErrors asserts a transient kscreen-doctor
// failure does not kill the watcher or clobber the good geometry. The daemon
// keeps the last known layout, which is the same policy connectLoop uses.
func TestWatchDisplaysSurvivesDetectErrors(t *testing.T) {
	sink := newRecordingSink()

	var calls int
	var mu sync.Mutex
	detect := func(context.Context) (input.Mapper, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls < 3 {
			return input.Mapper{}, errors.New("kscreen-doctor: exit status 1")
		}
		return twoScreens, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchDisplays(ctx, sink, detect, time.Millisecond, oneScreen)

	waitForPublish(t, sink)
	if got := sink.last(); got != twoScreens {
		t.Errorf("published %+v after recovering, want %+v", got, twoScreens)
	}
	if got := sink.count(); got != 1 {
		t.Errorf("published %d times, want 1 — errors must not publish", got)
	}
}

// TestWatchDisplaysStopsOnContextCancel asserts the watcher shuts down with the
// daemon rather than outliving it and holding the process open past SIGTERM.
func TestWatchDisplaysStopsOnContextCancel(t *testing.T) {
	sink := newRecordingSink()
	detect := func(context.Context) (input.Mapper, error) { return oneScreen, nil }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		watchDisplays(ctx, sink, detect, time.Millisecond, oneScreen)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watchDisplays did not return after its context was cancelled")
	}
}

// TestMapperSinksReachesEverySink: a layout change must reach both the
// handler (injected input) and the capture runner (barrier re-arm).
func TestMapperSinksReachesEverySink(t *testing.T) {
	a, b := newRecordingSink(), newRecordingSink()
	d := display.Rect{W: 1920, H: 1080}
	m := input.NewMapper(d, d)
	mapperSinks{a, b}.SetMapper(m)
	if a.count() != 1 || b.count() != 1 || a.last() != m || b.last() != m {
		t.Fatalf("sinks got %d and %d mappers, want 1 each", a.count(), b.count())
	}
}
