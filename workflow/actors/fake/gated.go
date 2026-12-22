package fake

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// Gated is a runtime whose calls, every call but Agent,
// wait until its gate is open, so a test decides when they are made.
type Gated struct {
	actors.Runtime
	mu   sync.Mutex
	gate chan struct{}
	// Waiting counts the calls that have reached the gate, and AtGate
	// those waiting there now.
	Waiting atomic.Int32
	AtGate  atomic.Int32
}

// NewGated returns rt behind a closed gate.
func NewGated(rt actors.Runtime) *Gated {
	return &Gated{Runtime: rt, gate: make(chan struct{})}
}

// SetOpen opens or closes the gate.
func (r *Gated) SetOpen(open bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.gate:
		if !open {
			r.gate = make(chan struct{})
		}
	default:
		if open {
			close(r.gate)
		}
	}
}

func (r *Gated) pass(ctx context.Context) error {
	r.Waiting.Add(1)
	r.AtGate.Add(1)
	defer r.AtGate.Add(-1)
	r.mu.Lock()
	gate := r.gate
	r.mu.Unlock()
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Gated) Start(ctx context.Context, req actors.StartRequest) (actors.StartResult, error) {
	if err := r.pass(ctx); err != nil {
		return actors.StartResult{}, err
	}
	return r.Runtime.Start(ctx, req)
}

func (r *Gated) Suspend(ctx context.Context, ref actors.ActorRef) error {
	if err := r.pass(ctx); err != nil {
		return err
	}
	return r.Runtime.Suspend(ctx, ref)
}

func (r *Gated) Checkpoint(ctx context.Context, ref actors.ActorRef) (int64, bool, error) {
	if err := r.pass(ctx); err != nil {
		return 0, false, err
	}
	return r.Runtime.Checkpoint(ctx, ref)
}

func (r *Gated) Revert(ctx context.Context, req actors.RevertRequest) error {
	if err := r.pass(ctx); err != nil {
		return err
	}
	return r.Runtime.Revert(ctx, req)
}

func (r *Gated) Delete(ctx context.Context, ref actors.ActorRef) error {
	if err := r.pass(ctx); err != nil {
		return err
	}
	return r.Runtime.Delete(ctx, ref)
}

func (r *Gated) Status(ctx context.Context, ref actors.ActorRef) (actors.Status, error) {
	if err := r.pass(ctx); err != nil {
		return actors.Status{}, err
	}
	return r.Runtime.Status(ctx, ref)
}
