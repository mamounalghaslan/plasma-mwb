package main

// awakeSettings is the keep-awake runner's view of the config.
type awakeSettings struct {
	Enabled, MatchLock bool
	Minutes            int
}

// awakeRunner keeps a Windows peer from locking. This is a stub: the runner
// itself arrives in a later change.
type awakeRunner struct{}

// setSettings applies new settings. It is safe on a nil runner, which is what
// --fake mode and a daemon still starting up have.
func (r *awakeRunner) setSettings(s awakeSettings) {}
