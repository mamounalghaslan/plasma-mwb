package main

import "time"

const (
	// probeTimeout is the idle timeout of the Wayland idle probe.
	probeTimeout = 5 * time.Second
	// proofSlack is the extra margin before "still active" counts as proof.
	proofSlack = time.Second
)

// activity turns idle/resume events from the idle probe into the time of the
// latest provable keyboard/mouse input. It has no clock and no locking: every
// method takes now, and a single goroutine owns it.
//
// A proof point (watcher start, or session unlock) invalidates earlier
// activity: after it, input is proven only by a resume, or by the probe staying
// active (never idling) until probeTimeout+proofSlack has passed.
type activity struct {
	watching   bool
	idle       bool      // probe currently reports idle
	idledAt    time.Time // when the probe last reported idle
	proofPoint time.Time // latest start or unlock
	proven     bool      // input after proofPoint is established
	idledSince bool      // probe was idle at or after proofPoint
}

// stayedActive reports whether the probe has been active since the proof point
// for long enough to prove input.
func (a *activity) stayedActive(now time.Time) bool {
	return !a.idle && !a.idledSince && !now.Before(a.proofPoint.Add(probeTimeout+proofSlack))
}

func (a *activity) started(now time.Time) {
	*a = activity{watching: true, proofPoint: now}
}

func (a *activity) lost() {
	a.watching = false
}

func (a *activity) unlocked(now time.Time) {
	a.proofPoint = now
	a.proven = false
	a.idledSince = a.idle
}

func (a *activity) idled(now time.Time) {
	// The protocol never sends a second idled without a resumed. If it did,
	// taking it at its word would move idledAt later, i.e. claim later input.
	if a.idle {
		return
	}
	if a.stayedActive(now) {
		a.proven = true
	}
	a.idle = true
	a.idledSince = true
	a.idledAt = now
}

func (a *activity) resumed(now time.Time) {
	a.idle = false
	a.proven = true
}

// lastInput returns when the user last provably gave input. ok is false when
// that is unknown or unproven.
func (a *activity) lastInput(now time.Time) (time.Time, bool) {
	if !a.watching {
		return time.Time{}, false
	}
	if a.idle {
		if !a.proven {
			return time.Time{}, false
		}
		return a.idledAt.Add(-probeTimeout), true
	}
	if a.proven || a.stayedActive(now) {
		return now, true
	}
	return time.Time{}, false
}
