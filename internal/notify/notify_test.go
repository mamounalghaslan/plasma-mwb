package notify

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/state"
)

type call struct {
	op      string // "notify" or "close"
	id      uint32 // replaces for notify, id for close
	summary string
	body    string
}

type fakePoster struct {
	mu    sync.Mutex
	calls []call
	next  uint32
}

func (f *fakePoster) Notify(replaces uint32, summary, body string) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{"notify", replaces, summary, body})
	f.next++
	return f.next, nil
}

func (f *fakePoster) Close(id uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{op: "close", id: id})
	return nil
}

func (f *fakePoster) waitFor(t *testing.T, n int) []call {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		got := append([]call(nil), f.calls...)
		f.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %d calls, got %v", n, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestBody(t *testing.T) {
	got := Body(state.Snapshot{RemoteName: "DESKTOP-1"})
	if !strings.HasPrefix(got, "You're controlling DESKTOP-1 from this machine") {
		t.Errorf("body %q does not start with the widget's sentence", got)
	}
	if !strings.HasSuffix(got, EscapeHint) {
		t.Errorf("body %q does not end with the escape hint", got)
	}
	if got := Body(state.Snapshot{}); !strings.Contains(got, "controlling Windows") {
		t.Errorf("no remote name: body %q should fall back to Windows", got)
	}
}

func TestWatchShowsWhileDrivingOnly(t *testing.T) {
	store := state.NewStore()
	store.Update(func(s *state.Snapshot) { s.RemoteName = "DESKTOP-1" })
	p := &fakePoster{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Watch(ctx, store, p); close(done) }()
	time.Sleep(20 * time.Millisecond) // let Watch subscribe

	set := func(d string) {
		store.Update(func(s *state.Snapshot) { s.Direction = d })
		time.Sleep(20 * time.Millisecond)
	}
	set(state.DirectionRemoteHere) // the peer driving here: no notification
	set(state.DirectionHereRemote)
	set(state.DirectionLocal)
	set(state.DirectionHereRemote)
	cancel()
	<-done

	got := p.waitFor(t, 4)
	want := []call{
		{op: "notify", id: 0, summary: AppName, body: Body(store.Get())},
		{op: "close", id: 1},
		{op: "notify", id: 0, summary: AppName, body: Body(store.Get())},
		{op: "close", id: 2},
	}
	if len(got) != len(want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("call %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
