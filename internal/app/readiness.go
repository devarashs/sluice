package app

import (
	"errors"
	"sync"
)

// Readiness is the switch a mode flips once it can take traffic and flips
// back when it starts to stop, so a load balancer polling /readyz drains it
// before the listener closes.
type Readiness struct {
	mu       sync.Mutex
	err      error
	stopping bool
}

// NewReadiness starts not ready, because nothing is listening yet.
func NewReadiness() *Readiness {
	return &Readiness{err: errors.New("starting")}
}

// Set records the current state: nil for ready, an error saying why not.
// Once the process is stopping it no longer has any effect.
func (r *Readiness) Set(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.stopping {
		r.err = err
	}
}

// stop makes the process not ready for good, whatever the mode reports while
// it drains.
func (r *Readiness) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopping = true
	r.err = errors.New("shutting down")
}

// Check reports the current state and satisfies admin.ReadinessFunc.
func (r *Readiness) Check() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}
