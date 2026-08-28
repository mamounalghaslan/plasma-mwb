// Package supervisor manages the reconnect lifecycle.
package supervisor

import (
	"math/rand/v2"
	"time"
)

const (
	baseDelay = time.Second
	maxDelay  = 30 * time.Second
)

// Backoff produces exponentially increasing delays with full jitter.
type Backoff struct {
	attempt int
}

// NewBackoff returns a Backoff at its base delay.
func NewBackoff() *Backoff { return &Backoff{} }

// Next returns the next delay and advances the sequence.
func (b *Backoff) Next() time.Duration {
	d := baseDelay << b.attempt
	if d > maxDelay || d <= 0 {
		d = maxDelay
	} else {
		b.attempt++
	}
	// Full jitter: uniform in [0, d].
	return time.Duration(rand.Int64N(int64(d) + 1))
}

// Reset returns the sequence to its base delay.
func (b *Backoff) Reset() { b.attempt = 0 }
