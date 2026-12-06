// Package state owns the daemon's connection state. Both the network layer
// and the D-Bus layer read and write it; neither owns it.
package state

import "sync"

// Phase is the coarse connection state.
type Phase string

const (
	Disconnected Phase = "disconnected"
	Connecting   Phase = "connecting"
	Connected    Phase = "connected"
	Errored      Phase = "error"
)

// Direction values: where the input currently goes. They match
// network.Direction's String, which cmd/mwbd tests.
const (
	// DirectionLocal: each machine uses its own input.
	DirectionLocal = "local"
	// DirectionRemoteHere: the peer drives this machine.
	DirectionRemoteHere = "remote-here"
	// DirectionHereRemote: this machine drives the peer.
	DirectionHereRemote = "here-remote"
)

// Snapshot is a consistent view of the daemon's state.
type Snapshot struct {
	Phase       Phase
	Host        string
	MachineName string
	RemoteName  string
	// Direction is one of the Direction* constants. The D-Bus HasFocus
	// property is derived from it, so it is not stored separately.
	Direction string
	// ControlWindows mirrors control_windows in the config.
	ControlWindows bool
	// WindowsScreen mirrors windows_screen in the config ("" = 16:9).
	WindowsScreen  string
	ConnectedSince int64
	LastError      string
	Configured     bool

	// KeepAwake, KeepAwakeMatchLock and KeepAwakeMinutes mirror
	// keep_windows_awake, keep_awake_match_lock and keep_awake_minutes in the
	// config.
	KeepAwake          bool
	KeepAwakeMatchLock bool
	KeepAwakeMinutes   uint32
	// LocalLockMinutes is Plasma's auto-lock timeout, 0 when it will not
	// auto-lock.
	LocalLockMinutes uint32
	// KeepingAwake is true while the daemon is sending keep-awake input.
	KeepingAwake bool
	// KeepAwakeError says why keep-awake cannot work right now, "" when it
	// can. It is separate from LastError, which belongs to the connection.
	KeepAwakeError string
}

// Store holds the current Snapshot and notifies subscribers on change.
type Store struct {
	mu   sync.Mutex
	snap Snapshot
	subs map[int]chan Snapshot
	next int
}

// NewStore returns a Store in the disconnected phase.
func NewStore() *Store {
	return &Store{
		snap: Snapshot{Phase: Disconnected, Direction: DirectionLocal},
		subs: make(map[int]chan Snapshot),
	}
}

// Get returns the current snapshot.
func (s *Store) Get() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

// Update mutates the snapshot and notifies subscribers if anything changed.
//
// The lock is held across the sends. That is safe because every send is
// non-blocking, so the work under the lock is bounded by the subscriber count.
// It does mean fn must not call back into the Store: Get, Update, Subscribe,
// or a cancel function called from within fn will deadlock.
func (s *Store) Update(fn func(*Snapshot)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	before := s.snap
	fn(&s.snap)
	after := s.snap
	if before == after {
		return
	}
	for _, ch := range s.subs {
		select {
		case ch <- after:
		default: // slow subscriber: drop, the next update supersedes it
		}
	}
}

// Subscribe returns a channel of snapshots and a cancel function. Calling
// cancel unregisters the subscriber and closes the channel; it is safe to call
// more than once.
func (s *Store) Subscribe() (<-chan Snapshot, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := s.next
	s.next++
	ch := make(chan Snapshot, 4)
	s.subs[id] = ch

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			// delete and close in the same critical section, so Update can
			// never observe a subscriber that is about to be closed.
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.subs, id)
			close(ch)
		})
	}
	return ch, cancel
}
