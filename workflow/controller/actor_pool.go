package controller

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// A workflow operation never calls the actor runtime itself: it asks an
// actorPool, which makes the call in one of its actorPoolSize goroutines, so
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
// outcome no operation takes is dropped after actorCallOutcomeTTL.
//
// Calls are repeatable, so what the pool loses when the controller restarts
// or the runtime is replaced, calls queued or in flight and outcomes not yet
// taken, is asked for again by the next operation; Agent Substrate carries
// on where the lost call stopped.
//
// The pool calls through the runtime's breaker (actorBreaker): while it is
// open, no call is queued, and a queued call is answered with the breaker's
// error without reaching the runtime.
//
// Beta. See https://github.com/argoproj/argo-workflows/issues/17931

const (
	// actorPoolSize is how many runtime calls are made at once.
	actorPoolSize = 8
	// actorCallOutcomeTTL is how long an outcome no operation takes is kept.
	actorCallOutcomeTTL = 10 * time.Minute
)

// actorPool makes the controller's calls to one actor runtime.
type actorPool struct {
	rt      actors.Runtime
	breaker *actorBreaker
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
	calls map[string]*actorCall
	// queue holds the calls not yet taken by a goroutine, oldest first.
	queue     []*actorCall
	stopped   bool
	sweptAt   time.Time
	submitted int
}

// actorCall is one runtime call for an actor.
type actorCall struct {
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

// newActorPool starts a pool calling rt. Its calls carry ctx's values, and
// are cancelled when it stops, not when ctx is.
func newActorPool(ctx context.Context, rt actors.Runtime, breaker *actorBreaker, now func() time.Time, requeue func(string)) *actorPool {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &actorPool{rt: rt, breaker: breaker, now: now, requeue: requeue, cancel: cancel, calls: map[string]*actorCall{}}
	p.cond = sync.NewCond(&p.mu)
	p.wg.Add(actorPoolSize)
	for range actorPoolSize {
		go p.work(ctx)
	}
	return p
}

// stop cancels the calls in flight, drops everything queued, and returns
// once every goroutine has.
func (p *actorPool) stop() {
	p.mu.Lock()
	p.stopped = true
	p.queue = nil
	p.mu.Unlock()
	p.cancel()
	p.cond.Broadcast()
	p.wg.Wait()
}

// errActorCallPending is wrapped by the error do returns while the call is
// queued or in flight. It is transient, so a node waits Pending with its
// message.
var errActorCallPending = errors.New("actor runtime call in flight")

type actorCallPendingError struct{ message string }

func (e *actorCallPendingError) Error() string { return e.message }

func (e *actorCallPendingError) Is(target error) bool { return target == errActorCallPending }

func actorCallPending(message string) error {
	return actors.Transient(&actorCallPendingError{message: message})
}

// isActorCallPending reports whether err says the call has not returned yet.
func isActorCallPending(err error) bool { return errors.Is(err, errActorCallPending) }

// do returns the outcome of the call id for actor, made by call, if it has
// returned, and forgets it. Otherwise it queues the call, unless the actor
// has a call out already, and returns a pending error with message, so that
// the operation waits for the workflow to be queued again. While the breaker
// is open it returns the breaker's error instead, and queues nothing.
func (p *actorPool) do(wfKey, actor, op, caller, id, message string, call func(context.Context, actors.Runtime) (any, error)) (any, error) {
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
			return nil, actorCallPending(message)
		}
	}
	if p.stopped {
		return nil, actors.Transient(errors.New("the actor runtime is being replaced"))
	}
	probe, err := p.breaker.allow(now)
	if err != nil {
		return nil, err
	}
	c := &actorCall{id: id, op: op, caller: caller, wfKey: wfKey, call: call, probe: probe}
	p.calls[actor] = c
	p.queue = append(p.queue, c)
	p.submitted++
	p.cond.Signal()
	return nil, actorCallPending(message)
}

// asked reports whether the actor has a call for caller, of one of ops,
// queued, in flight or returned and not yet taken, and whether it has
// returned.
func (p *actorPool) asked(actor, caller string, ops []string) (asked, answered bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.calls[actor]
	if !ok || c.caller != caller || !slices.Contains(ops, c.op) {
		return false, false
	}
	return true, c.done
}

// sweep drops, at most every minute, the outcomes no operation took in
// actorCallOutcomeTTL. p.mu is held.
func (p *actorPool) sweep(now time.Time) {
	if now.Sub(p.sweptAt) < time.Minute {
		return
	}
	p.sweptAt = now
	for actor, c := range p.calls {
		if c.done && now.Sub(c.answered) > actorCallOutcomeTTL {
			delete(p.calls, actor)
		}
	}
}

// work makes the queued calls, with ctx, until the pool stops.
func (p *actorPool) work(ctx context.Context) {
	defer p.wg.Done()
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
			p.breaker.record(c.probe, err, p.now())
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

// actorCaller makes the runtime calls of one workflow operation, made through
// the controller's actor pool. Agent makes no call to Agent Substrate, so it
// is answered at once.
type actorCaller struct {
	pool  *actorPool
	wfKey string
}

// actorPoolCall makes the call op for actor ref, for caller, with args
// naming what else varies, through c's pool.
func actorPoolCall[T any](c *actorCaller, ref actors.ActorRef, op, caller, args, message string, call func(context.Context, actors.Runtime) (T, error)) (T, error) {
	v, err := c.pool.do(c.wfKey, ref.String(), op, caller, op+"/"+caller+"/"+args, message, func(ctx context.Context, rt actors.Runtime) (any, error) {
		return call(ctx, rt)
	})
	res, _ := v.(T)
	return res, err
}

// actorCleanupCaller is the caller of the calls a finished workflow's
// cleanup makes; the other calls are for the node they name.
const actorCleanupCaller = "cleanup"

// The ops of the calls.
const (
	actorOpStart      = "start"
	actorOpPrepare    = "prepare"
	actorOpSuspend    = "suspend"
	actorOpCheckpoint = "checkpoint"
	actorOpRevert     = "revert"
	actorOpDelete     = "delete"
	actorOpStatus     = "status"
)

// actorSettleOps are the ops that settle the actor of an ended step.
var actorSettleOps = []string{actorOpSuspend, actorOpRevert, actorOpDelete}

// asked reports whether a call for the actor, for caller, of one of ops,
// is out or has returned and waits to be taken, and whether it has
// returned.
func (c *actorCaller) asked(ref actors.ActorRef, caller string, ops ...string) (asked, answered bool) {
	return c.pool.asked(ref.String(), caller, ops)
}

func (c *actorCaller) Agent(ctx context.Context, namespace string) (actors.AgentInfo, error) {
	return c.pool.rt.Agent(ctx, namespace)
}

func (c *actorCaller) Start(caller string, req actors.StartRequest) (actors.StartResult, error) {
	return actorPoolCall(c, req.Actor, actorOpStart, caller, "", "the actor is starting", func(ctx context.Context, rt actors.Runtime) (actors.StartResult, error) {
		return rt.Start(ctx, req)
	})
}

// Prepare is Start with req.Prepare set: it makes the actor exist without
// resuming it.
func (c *actorCaller) Prepare(caller string, req actors.StartRequest) (actors.StartResult, error) {
	return actorPoolCall(c, req.Actor, actorOpPrepare, caller, "", "creating the actor while argo-agent starts", func(ctx context.Context, rt actors.Runtime) (actors.StartResult, error) {
		return rt.Start(ctx, req)
	})
}

func (c *actorCaller) Suspend(caller string, ref actors.ActorRef) error {
	_, err := actorPoolCall(c, ref, actorOpSuspend, caller, "", "suspending the actor", func(ctx context.Context, rt actors.Runtime) (struct{}, error) {
		return struct{}{}, rt.Suspend(ctx, ref)
	})
	return err
}

// actorCheckpoint is the outcome of Checkpoint.
type actorCheckpoint struct {
	generation int64
	stored     bool
}

func (c *actorCaller) Checkpoint(caller string, ref actors.ActorRef) (int64, bool, error) {
	cp, err := actorPoolCall(c, ref, actorOpCheckpoint, caller, "", actorCheckpointMessage, func(ctx context.Context, rt actors.Runtime) (actorCheckpoint, error) {
		gen, stored, err := rt.Checkpoint(ctx, ref)
		return actorCheckpoint{gen, stored}, err
	})
	return cp.generation, cp.stored, err
}

func (c *actorCaller) Revert(caller string, req actors.RevertRequest) error {
	_, err := actorPoolCall(c, req.Actor, actorOpRevert, caller, strconv.FormatInt(req.Generation, 10), "reverting the actor to its checkpoint", func(ctx context.Context, rt actors.Runtime) (struct{}, error) {
		return struct{}{}, rt.Revert(ctx, req)
	})
	return err
}

func (c *actorCaller) Delete(caller string, ref actors.ActorRef) error {
	_, err := actorPoolCall(c, ref, actorOpDelete, caller, "", "deleting the actor", func(ctx context.Context, rt actors.Runtime) (struct{}, error) {
		return struct{}{}, rt.Delete(ctx, ref)
	})
	return err
}

func (c *actorCaller) Status(caller string, ref actors.ActorRef) (actors.Status, error) {
	return actorPoolCall(c, ref, actorOpStatus, caller, "", "polling the actor", func(ctx context.Context, rt actors.Runtime) (actors.Status, error) {
		return rt.Status(ctx, ref)
	})
}
