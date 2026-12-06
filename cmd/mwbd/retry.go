package main

import (
	"errors"
	"syscall"
	"time"

	"github.com/mamounalghaslan/plasma-mwb/internal/supervisor"
)

// refusedRetryInterval is how often connectLoop redials a host that refuses.
//
// A refusal means the machine is up and answering but nothing listens on the
// port. That is what PowerToys looks like while Windows is locked: it closes
// its listener until the user signs back in. Backing off then only delays the
// reconnect after the unlock, by up to the 30 s cap. A refused dial on a LAN
// costs one SYN and one RST, so redialling every second is cheap, and the link
// comes back within a second of the port reopening.
const refusedRetryInterval = time.Second

// dialRetry decides how long connectLoop waits after a failed dial, and
// whether the attempt is worth reporting. Failures other than a refusal (an
// unreachable host, a timeout, a failed handshake) use the exponential
// backoff, which a refusal leaves where it was.
//
// Once a host has refused, the redials that follow are quiet: connectLoop
// skips the display re-detect and the "connecting" phase (the widget would
// otherwise flip between connecting and error every second) and logs at debug
// level. The first refusal from a host is reported as usual.
type dialRetry struct {
	backoff *supervisor.Backoff
	// refused is the address whose last dial was refused, or "" if the last
	// attempt was anything else.
	refused string
}

func newDialRetry() *dialRetry {
	return &dialRetry{backoff: supervisor.NewBackoff()}
}

// isRefused reports whether a dial failed because nothing listens on the port.
func isRefused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }

// quiet reports whether the next dial to addr is a redial of a host that has
// been refusing.
func (r *dialRetry) quiet(addr string) bool { return r.refused != "" && r.refused == addr }

// failed records a failed dial to addr and returns the delay before the next
// one, and whether this failure repeats the previous one quietly.
func (r *dialRetry) failed(addr string, err error) (time.Duration, bool) {
	if !isRefused(err) {
		r.refused = ""
		return r.backoff.Next(), false
	}
	quiet := r.quiet(addr)
	r.refused = addr
	return refusedRetryInterval, quiet
}

// next returns the backoff delay for a failure that is not a dial, such as a
// missing key or a connection that ended. The next dial is reported.
func (r *dialRetry) next() time.Duration {
	r.refused = ""
	return r.backoff.Next()
}

// reset starts over: the backoff returns to its base delay and the next dial
// is reported. For a completed handshake and for an explicit Connect.
func (r *dialRetry) reset() {
	r.backoff.Reset()
	r.refused = ""
}
