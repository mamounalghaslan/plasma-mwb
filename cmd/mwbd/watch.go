// cmd/mwbd/watch.go
package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/input"
)

// displayPollInterval is how often the daemon re-samples the display layout.
//
// connectLoop already re-detects before every dial, but that only fires when a
// connection drops. Once the heartbeat keeps links alive indefinitely, a monitor
// plugged in mid-session was never noticed: the daemon kept mapping against the
// layout that existed when it last connected. kscreen-doctor costs ~20ms, so
// polling at this rate is well under a 1% duty cycle.
const displayPollInterval = 5 * time.Second

// mapperSink receives republished coordinate mappers. *network.Handler
// implements it; tests substitute a recorder.
type mapperSink interface {
	SetMapper(input.Mapper)
}

// mapperSinks fans a republished mapper out to several sinks: the handler,
// which maps injected input with it, and the capture runner, which re-arms the
// barrier on any layout change.
type mapperSinks []mapperSink

func (s mapperSinks) SetMapper(m input.Mapper) {
	for _, sink := range s {
		sink.SetMapper(m)
	}
}

// watchDisplays re-samples the display layout on every tick and republishes the
// mapper whenever it differs from the last one published.
//
// A detect error leaves the previous geometry in place rather than clobbering it
// with a zero mapper: a transient kscreen-doctor failure must not confine the
// cursor to a corner. This is the same policy connectLoop applies.
func watchDisplays(
	ctx context.Context,
	sink mapperSink,
	detect func(context.Context) (input.Mapper, error),
	interval time.Duration,
	initial input.Mapper,
) {
	t := time.NewTicker(interval)
	defer t.Stop()

	last := initial
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m, err := detect(ctx)
			if err != nil {
				slog.Debug("display re-detect failed; keeping previous geometry", "err", err)
				continue
			}
			if m == last {
				continue
			}
			slog.Info("display layout changed; remapping", "from", last, "to", m)
			sink.SetMapper(m)
			last = m
		}
	}
}
