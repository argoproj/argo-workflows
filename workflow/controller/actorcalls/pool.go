// Package actorcalls makes the workflow controller's calls to the actor
// runtime.
//
// A workflow operation never calls the actor runtime itself: it asks a
// Pool, which makes the call in one of its PoolSize goroutines, so
// a slow or unreachable Agent Substrate holds pool goroutines, never the
// workflow workers that workflows without actor steps also need.
//
// The pool keeps at most one call per actor, keyed by the actor's name,
// queued or in flight. When the call returns, the pool keeps its outcome and
// queues the workflow at once; the workflow's next operation takes the
// outcome, which is then forgotten, and applies it. An operation that asks
// for a call while one is out for the actor waits for it. Each call is named
// by the request it makes and the node (or cleanup) it is for: an outcome
// asked for by another name is dropped, and the call asked for is made. An
// outcome no operation takes is dropped after outcomeTTL.
//
// Calls are repeatable, so what the pool loses when the controller restarts
// or the runtime is replaced, calls queued or in flight and outcomes not yet
// taken, is asked for again by the next operation; Agent Substrate carries
// on where the lost call stopped. A controller that starts looks at every
// workflow; one that replaces the runtime queues the workflows Stop returns.
//
// The pool calls through the runtime's breaker (Breaker): while it is
// open, no call is queued, and a queued call is answered with the breaker's
// error without reaching the runtime.
package actorcalls

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

const (
	// PoolSize is how many runtime calls are made at once.
	PoolSize = 8
	// outcomeTTL is how long an outcome no operation takes is kept.
	outcomeTTL = 10 * time.Minute
)

// Pool makes the controller's calls to one actor runtime.
type Pool struct {
	rt      actors.Runtime
	breaker *Breaker
	// now is the breaker's clock.
	now func() time.Time
	// requeue queues a workflow, by key, at once.
	requeue func(key string)

	// cancel cancels the calls in flight.
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu   sync.Mutex
	cond *sync.Cond
	// calls holds each actor's call, queued, in flight or answered, by
	// actor.
	calls map[string]*request
	// queue holds the calls not yet taken by a goroutine, oldest first.
	queue   []*request
	stopped bool
	sweptAt time.Time
}

// request is one runtime call for an actor.
type request struct {
	// id names the request: its op, the node, or cleanup, it is for
	// (caller), and its arguments where they vary.
	id     string
	op     string
	caller string
	// wfKey is the workflow queued when the call returns.
	wfKey string
	call  func(context.Context, actors.Runtime) (any, error)
	// probe is set when the breaker let the call through as its probe.
	probe bool

	done     bool
	value    any
	err      error
	answered time.Time
}

// NewPool starts a pool calling rt. Its calls carry ctx's values, and
// are cancelled when it stops, not when ctx is.
func NewPool(ctx context.Context, rt actors.Runtime, breaker *Breaker, now func() time.Time, requeue func(string)) *Pool {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &Pool{rt: rt, breaker: breaker, now: now, requeue: requeue, cancel: cancel, calls: map[string]*request{}}
	p.cond = sync.NewCond(&p.mu)
	for range PoolSize {
		p.wg.Go(func() { p.work(ctx) })
	}
	return p
}

// Outstanding counts the calls queued or in flight. Tests wait for it to
// reach 0, when every outcome can be taken.
func (p *Pool) Outstanding() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.calls {
		if !c.done {
			n++
		}
	}
	return n
}

// Stop cancels the calls in flight, drops everything queued, and returns
// once every goroutine has. It returns the keys of the workflows whose calls
// had not returned, each once: they wait to be queued, which only the caller
// knows whether to do.
func (p *Pool) Stop() []string {
	p.mu.Lock()
	p.stopped = true
	p.queue = nil
	dropped := map[string]bool{}
	for actor, c := range p.calls {
		if !c.done {
			dropped[c.wfKey] = true
			delete(p.calls, actor)
		}
	}
	p.mu.Unlock()
	p.cancel()
	p.cond.Broadcast()
	p.wg.Wait()
	return slices.Sorted(maps.Keys(dropped))
}

// errPending is wrapped by the error do returns while the call is
// queued or in flight. It is transient, so a node waits Pending with its
// message.
var errPending = errors.New("actor runtime call in flight")

type pendingError struct{ message string }

func (e *pendingError) Error() string { return e.message }

func (e *pendingError) Is(target error) bool { return target == errPending }

func pending(message string) error {
	return actors.Transient(&pendingError{message: message})
}

// IsPending reports whether err says the call has not returned yet.
func IsPending(err error) bool { return errors.Is(err, errPending) }

// do returns the outcome of the call id for actor, made by call, if it has
// returned, and forgets it. Otherwise it queues the call, unless the actor
// has a call out already, and returns a pending error with message, so that
// the operation waits for the workflow to be queued again. While the breaker
// is open it returns the breaker's error instead, and queues nothing.
func (p *Pool) do(wfKey, actor, op, caller, id, message string, call func(context.Context, actors.Runtime) (any, error)) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.sweep(now)
	if c, ok := p.calls[actor]; ok {
		switch {
		case c.done && c.id == id:
			delete(p.calls, actor)
			return c.value, c.err
		case c.done:
			// The outcome of a call no longer asked for.
			delete(p.calls, actor)
		default:
			if c.id != id {
				message = "waiting for an earlier actor runtime call for the actor to return"
			}
			return nil, pending(message)
		}
	}
	if p.stopped {
		return nil, actors.Transient(errors.New("the actor runtime is being replaced"))
	}
	probe, err := p.breaker.allow(now)
	if err != nil {
		return nil, err
	}
	c := &request{id: id, op: op, caller: caller, wfKey: wfKey, call: call, probe: probe}
	p.calls[actor] = c
	p.queue = append(p.queue, c)
	p.cond.Signal()
	return nil, pending(message)
}

// asked reports whether the actor has a call for caller, of one of ops,
// queued, in flight or returned and not yet taken, and whether it has
// returned.
func (p *Pool) asked(actor, caller string, ops []string) (asked, answered bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.calls[actor]
	if !ok || c.caller != caller || !slices.Contains(ops, c.op) {
		return false, false
	}
	return true, c.done
}

// sweep drops, at most every minute, the outcomes no operation took in
// outcomeTTL. p.mu is held.
func (p *Pool) sweep(now time.Time) {
	if now.Sub(p.sweptAt) < time.Minute {
		return
	}
	p.sweptAt = now
	for actor, c := range p.calls {
		if c.done && now.Sub(c.answered) > outcomeTTL {
			delete(p.calls, actor)
		}
	}
}

// work makes the queued calls, with ctx, until the pool stops.
func (p *Pool) work(ctx context.Context) {
	for {
		p.mu.Lock()
		for len(p.queue) == 0 && !p.stopped {
			p.cond.Wait()
		}
		if p.stopped {
			p.mu.Unlock()
			return
		}
		c := p.queue[0]
		p.queue = p.queue[1:]
		p.mu.Unlock()

		var value any
		var err error
		if refusal := p.breaker.refusal(p.now()); refusal != nil && !c.probe {
			// Opened since the call was queued.
			err = refusal
		} else {
			value, err = c.call(ctx, p.rt)
			p.breaker.Record(c.probe, err, p.now())
		}

		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			return
		}
		c.done, c.value, c.err, c.answered = true, value, err, p.now()
		p.mu.Unlock()
		p.requeue(c.wfKey)
	}
}

// Caller makes the runtime calls of one workflow operation, made through
// the controller's actor pool. Agent makes no call to Agent Substrate, so it
// is answered at once.
type Caller struct {
	pool  *Pool
	wfKey string
}

// NewCaller returns the caller of the operation of the workflow wfKey,
// which pool queues when a call returns.
func NewCaller(pool *Pool, wfKey string) *Caller {
	return &Caller{pool: pool, wfKey: wfKey}
}

// poolCall makes the call op for actor ref, for caller, with args
// naming what else varies, through c's pool.
func poolCall[T any](c *Caller, ref actors.ActorRef, op, caller, args, message string, call func(context.Context, actors.Runtime) (T, error)) (T, error) {
	v, err := c.pool.do(c.wfKey, ref.String(), op, caller, op+"/"+caller+"/"+args, message, func(ctx context.Context, rt actors.Runtime) (any, error) {
		return call(ctx, rt)
	})
	res, _ := v.(T)
	return res, err
}

// CheckpointMessage is the message of a node waiting for its actor's
// checkpoint.
const CheckpointMessage = "checkpointing actor before step"

// CleanupCaller is the caller of the calls a finished workflow's
// cleanup makes; the other calls are for the node they name.
const CleanupCaller = "cleanup"

// The ops of the calls.
const (
	opStart      = "start"
	opPrepare    = "prepare"
	opSuspend    = "suspend"
	opCheckpoint = "checkpoint"
	opRevert     = "revert"
	opDelete     = "delete"
	OpStatus     = "status"
)

// SettleOps are the ops that settle the actor of an ended step.
var SettleOps = []string{opSuspend, opRevert, opDelete}

// Asked reports whether a call for the actor, for caller, of one of ops,
// is out or has returned and waits to be taken, and whether it has
// returned.
func (c *Caller) Asked(ref actors.ActorRef, caller string, ops ...string) (asked, answered bool) {
	return c.pool.asked(ref.String(), caller, ops)
}

func (c *Caller) Agent(ctx context.Context, namespace string) (actors.AgentInfo, error) {
	return c.pool.rt.Agent(ctx, namespace)
}

func (c *Caller) Start(caller string, req actors.StartRequest) (actors.StartResult, error) {
	return poolCall(c, req.Actor, opStart, caller, "", "the actor is starting", func(ctx context.Context, rt actors.Runtime) (actors.StartResult, error) {
		return rt.Start(ctx, req)
	})
}

// Prepare is Start with req.Prepare set: it makes the actor exist without
// resuming it.
func (c *Caller) Prepare(caller string, req actors.StartRequest) (actors.StartResult, error) {
	return poolCall(c, req.Actor, opPrepare, caller, "", "creating the actor while argo-agent starts", func(ctx context.Context, rt actors.Runtime) (actors.StartResult, error) {
		return rt.Start(ctx, req)
	})
}

func (c *Caller) Suspend(caller string, ref actors.ActorRef) error {
	_, err := poolCall(c, ref, opSuspend, caller, "", "suspending the actor", func(ctx context.Context, rt actors.Runtime) (struct{}, error) {
		return struct{}{}, rt.Suspend(ctx, ref)
	})
	return err
}

// checkpoint is the outcome of Checkpoint.
type checkpoint struct {
	generation int64
	stored     bool
}

func (c *Caller) Checkpoint(caller string, ref actors.ActorRef) (int64, bool, error) {
	cp, err := poolCall(c, ref, opCheckpoint, caller, "", CheckpointMessage, func(ctx context.Context, rt actors.Runtime) (checkpoint, error) {
		gen, stored, err := rt.Checkpoint(ctx, ref)
		return checkpoint{gen, stored}, err
	})
	return cp.generation, cp.stored, err
}

func (c *Caller) Revert(caller string, req actors.RevertRequest) error {
	_, err := poolCall(c, req.Actor, opRevert, caller, strconv.FormatInt(req.Generation, 10), "reverting the actor to its checkpoint", func(ctx context.Context, rt actors.Runtime) (struct{}, error) {
		return struct{}{}, rt.Revert(ctx, req)
	})
	return err
}

func (c *Caller) Delete(caller string, ref actors.ActorRef) error {
	_, err := poolCall(c, ref, opDelete, caller, "", "deleting the actor", func(ctx context.Context, rt actors.Runtime) (struct{}, error) {
		return struct{}{}, rt.Delete(ctx, ref)
	})
	return err
}

func (c *Caller) Status(caller string, ref actors.ActorRef) (actors.Status, error) {
	return poolCall(c, ref, OpStatus, caller, "", "polling the actor", func(ctx context.Context, rt actors.Runtime) (actors.Status, error) {
		return rt.Status(ctx, ref)
	})
}
