package main

import (
	"testing"
	"time"
)

var activityT0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func expectInput(t *testing.T, a *activity, now time.Time, want time.Time, wantOK bool) {
	t.Helper()
	got, ok := a.lastInput(now)
	if ok != wantOK {
		t.Fatalf("lastInput(%v) ok = %v, want %v", now.Sub(activityT0), ok, wantOK)
	}
	if ok && !got.Equal(want) {
		t.Fatalf("lastInput(%v) = t0+%v, want t0+%v", now.Sub(activityT0), got.Sub(activityT0), want.Sub(activityT0))
	}
}

func TestActivityUnprovenRightAfterStart(t *testing.T) {
	var a activity
	a.started(activityT0)
	expectInput(t, &a, activityT0.Add(3*time.Second), time.Time{}, false)
}

func TestActivityProvenByStayingActive(t *testing.T) {
	var a activity
	a.started(activityT0)
	now := activityT0.Add(6 * time.Second)
	expectInput(t, &a, now, now, true)
}

func TestActivityNotProvenIfIdledBeforeProof(t *testing.T) {
	var a activity
	a.started(activityT0)
	a.idled(activityT0.Add(5 * time.Second))
	expectInput(t, &a, activityT0.Add(10*time.Second), time.Time{}, false)
}

func TestActivityResumedProves(t *testing.T) {
	var a activity
	a.started(activityT0)
	a.idled(activityT0.Add(5 * time.Second))
	a.resumed(activityT0.Add(60 * time.Second))
	now := activityT0.Add(61 * time.Second)
	expectInput(t, &a, now, now, true)
}

func TestActivityIdledKeepsLastInput(t *testing.T) {
	var a activity
	a.started(activityT0)
	a.idled(activityT0.Add(100 * time.Second))
	expectInput(t, &a, activityT0.Add(200*time.Second), activityT0.Add(95*time.Second), true)
}

func TestActivityUnlockResetsProof(t *testing.T) {
	var a activity
	a.started(activityT0)
	expectInput(t, &a, activityT0.Add(8*time.Second), activityT0.Add(8*time.Second), true)
	a.unlocked(activityT0.Add(10 * time.Second))
	expectInput(t, &a, activityT0.Add(12*time.Second), time.Time{}, false)
	now := activityT0.Add(16 * time.Second)
	expectInput(t, &a, now, now, true)
}

func TestActivityUnlockWithoutNewInput(t *testing.T) {
	var a activity
	a.started(activityT0)
	expectInput(t, &a, activityT0.Add(8*time.Second), activityT0.Add(8*time.Second), true)
	a.unlocked(activityT0.Add(10 * time.Second))
	a.idled(activityT0.Add(13 * time.Second))
	expectInput(t, &a, activityT0.Add(20*time.Second), time.Time{}, false)
}

func TestActivityLostIsUnknown(t *testing.T) {
	var a activity
	a.started(activityT0)
	expectInput(t, &a, activityT0.Add(8*time.Second), activityT0.Add(8*time.Second), true)
	a.lost()
	expectInput(t, &a, activityT0.Add(9*time.Second), time.Time{}, false)
	expectInput(t, &a, activityT0.Add(60*time.Second), time.Time{}, false)
}

func TestActivityZeroValueIsUnknown(t *testing.T) {
	var a activity
	expectInput(t, &a, activityT0, time.Time{}, false)
}

// A second idled without a resumed in between must not move the idle time
// later: that would claim input that did not happen.
func TestActivityRepeatedIdledKeepsTheFirst(t *testing.T) {
	var a activity
	a.started(activityT0)
	a.idled(activityT0.Add(10 * time.Second)) // idled before proof: unproven
	a.resumed(activityT0.Add(12 * time.Second))
	a.idled(activityT0.Add(20 * time.Second))
	a.idled(activityT0.Add(50 * time.Second)) // repeated, ignored
	expectInput(t, &a, activityT0.Add(60*time.Second), activityT0.Add(15*time.Second), true)
}
