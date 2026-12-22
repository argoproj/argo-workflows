// Package actorcalls makes the workflow controller's calls to the actor
// runtime.
//
// A workflow operation never calls the actor runtime itself: it asks a Pool,
// which makes the call in one of its goroutines, so a slow or unreachable
// actor runtime holds pool goroutines, never the workflow workers that
// workflows without actor steps also need.
//
// The pool has two lanes. A start, a suspend or a checkpoint can wait for an
// actor to resume or for a snapshot to be stored, for up to minutes, so these
// slow calls have SlowCallWorkers goroutines of their own. Status, revert and
// delete calls answer in seconds and have FastCallWorkers goroutines, so
// crash polling and cleanup never wait behind snapshots.
//
// The calls go through a pool, and not through a reconciler of their own per
// actor, because the workflow is the record of its actors: which actor a
// node uses, its checkpoint and whether it must be suspended, reverted or
// deleted are in the workflow's status and decided by its operation, as for
// a node's pod. A reconciler would need a second record, kept in step with
// the workflow's, for the same decisions. The pool only makes the calls the
// operation decides on, so it keeps nothing that a restart could lose.
//
// The pool keeps at most one call per actor, keyed by the actor's namespace
// and name, queued or in flight. When the call returns, the pool keeps its
// outcome and has the controller queue the workflow, when it chooses, telling
// it whether the same call is made again (request.retried); the workflow's next
// operation takes the outcome,
// which is then forgotten, and applies it. A status call that finds the actor
// well queues nothing, as the operation that asked for it has queued the next
// poll. An operation that asks for a call while one is out for the actor waits
// for it, and is queued once it returns, whatever its outcome. Each call
// is named by the request it makes and the node (or cleanup) it is for: an
// outcome asked for by another name is dropped, and the call asked for is
// made. An outcome no operation takes is dropped after outcomeTTL.
//
// Calls are repeatable, so what the pool loses when the controller restarts
// or the runtime is replaced, calls queued or in flight and outcomes not yet
// taken, is asked for again by the next operation; the runtime carries on
// where the lost call stopped. Stop returns the workflows whose calls it
// dropped, for the caller to queue.
package actorcalls

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

const (
	// SlowCallWorkers is how many start, suspend and checkpoint calls are
	// made at once.
	SlowCallWorkers = 16
	// FastCallWorkers is how many status, revert and delete calls are made
	// at once.
	FastCallWorkers = 8
	// outcomeTTL is how long an outcome no operation takes is kept.
	outcomeTTL = 10 * time.Minute
)

// Pool makes the controller's calls to one actor runtime.
type Pool struct {
	rt actors.Runtime
	// requeue queues a workflow, by key, whose call returned, when it chooses.
	// retried says that the call failed and is made again. It is not told of a status call that found the actor well,
	// unless another call waited for it.
	requeue func(key string, retried bool)
	// onPanic is told of each call that panicked.
	onPanic func(ctx context.Context)

	// slow and fast hold the actors whose calls wait for a goroutine of
	// their lane.
	slow, fast workqueue.TypedInterface[string]
	// cancel cancels the calls in flight.
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu sync.Mutex
	// calls holds each actor's call that is queued or in flight, by actor.
	calls map[string]*request
	// outcomes holds each actor's call that returned and that no operation
	// has taken yet, by actor, for outcomeTTL.
	outcomes *cache.Expiring
	stopped  bool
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

	value any
	err   error
	// waited is set once an operation asked for another call for the actor
	// while this one was out: nothing else queues the workflow to ask again.
	waited bool
}

// actorWell reports whether c is a status call that found its actor well, so
// changes nothing.
func (c *request) actorWell() bool {
	status, ok := c.value.(actors.Status)
	return ok && c.err == nil && status.State != actors.StateCrashed
}

// retried reports whether c failed in a way that has the controller make it
// again, for as long as it fails: for a moment (actors.IsTransient), or when
// settling or polling the actor. Any other error is final: it ends the step,
// or its retry, or records that the actor crashed or has gone.
func (c *request) retried() bool {
	switch {
	case c.err == nil:
		return false
	case actors.IsTransient(c.err):
		return true
	}
	switch c.op {
	case opStart, opCheckpoint, opRevert:
		return false
	case opSuspend, OpStatus:
		return !errors.Is(c.err, actors.ErrNotFound) && !errors.Is(c.err, actors.ErrCrashed)
	}
	return true
}

// NewPool starts a pool calling rt. Its calls carry ctx's values, and are
// cancelled when it stops, not when ctx is. clock times its outcomes, requeue
// queues the workflow of a call that returned, given whether it is made again,
// unless it is a status call that found the actor well, and onPanic is told of each call that panicked.
func NewPool(ctx context.Context, rt actors.Runtime, clock clock.Clock, requeue func(key string, retried bool), onPanic func(context.Context)) *Pool {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &Pool{
		rt:       rt,
		requeue:  requeue,
		onPanic:  onPanic,
		slow:     workqueue.NewTyped[string](),
		fast:     workqueue.NewTyped[string](),
		cancel:   cancel,
		calls:    map[string]*request{},
		outcomes: cache.NewExpiringWithClock(clock),
	}
	for range SlowCallWorkers {
		p.wg.Go(func() { p.work(ctx, p.slow) })
	}
	for range FastCallWorkers {
		p.wg.Go(func() { p.work(ctx, p.fast) })
	}
	return p
}

// Stop cancels the calls in flight, drops everything queued, and returns
// once every goroutine has. It returns the keys of the workflows whose calls
// had not returned, each once: they wait to be queued, which only the caller
// knows whether to do. A pool that has stopped makes no more calls.
func (p *Pool) Stop() []string {
	p.mu.Lock()
	p.stopped = true
	dropped := map[string]bool{}
	for _, c := range p.calls {
		dropped[c.wfKey] = true
	}
	clear(p.calls)
	p.mu.Unlock()
	p.cancel()
	p.slow.ShutDown()
	p.fast.ShutDown()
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

// errStopped is the error of a call asked of a pool that has stopped, as
// when the runtime is being replaced.
var errStopped = actors.Transient(errors.New("the actor runtime is being replaced"))

// do returns the outcome of the call id for actor, made by call, if it has
// returned, and forgets it. Otherwise it returns errStopped if the pool has
// stopped, or queues the call in op's lane, unless the actor has a call out
// already, and returns a pending error with message, so that the operation
// waits for the workflow to be queued again.
func (p *Pool) do(wfKey, actor, op, caller, id, message string, call func(context.Context, actors.Runtime) (any, error)) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.outcomes.Get(actor); ok {
		// Taken, or no longer asked for.
		p.outcomes.Delete(actor)
		if c := v.(*request); c.id == id {
			return c.value, c.err
		}
	}
	if c, ok := p.calls[actor]; ok {
		if c.id != id {
			c.waited = true
			message = "waiting for an earlier actor runtime call for the actor to return"
		}
		return nil, pending(message)
	}
	if p.stopped {
		return nil, errStopped
	}
	p.calls[actor] = &request{id: id, op: op, caller: caller, wfKey: wfKey, call: call}
	p.lane(op).Add(actor)
	return nil, pending(message)
}

// asked reports whether the actor has a call for caller, of one of ops,
// queued, in flight or returned and not yet taken, and whether it has
// returned.
func (p *Pool) asked(actor, caller string, ops []string) (asked, answered bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.calls[actor]
	if !ok {
		v, returned := p.outcomes.Get(actor)
		if !returned {
			return false, false
		}
		c, answered = v.(*request), true
	}
	if c.caller != caller || !slices.Contains(ops, c.op) {
		return false, false
	}
	return true, answered
}

// lane returns the queue of op's calls.
func (p *Pool) lane(op string) workqueue.TypedInterface[string] {
	switch op {
	case opStart, opSuspend, opCheckpoint:
		return p.slow
	}
	return p.fast
}

// work makes the calls queued in queue, with ctx, until the pool stops.
func (p *Pool) work(ctx context.Context, queue workqueue.TypedInterface[string]) {
	for {
		actor, shutdown := queue.Get()
		if shutdown {
			return
		}
		p.mu.Lock()
		c := p.calls[actor]
		p.mu.Unlock()
		if c == nil {
			// Dropped by Stop.
			queue.Done(actor)
			continue
		}
		c.value, c.err = p.make(ctx, c)

		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			queue.Done(actor)
			return
		}
		delete(p.calls, actor)
		p.outcomes.Set(actor, c, outcomeTTL)
		quiet := c.actorWell() && !c.waited
		p.mu.Unlock()
		queue.Done(actor)
		if !quiet {
			p.requeue(c.wfKey, c.retried())
		}
	}
}

// make makes the call c. If it panics, that is its error, so only the step or
// cleanup it is for fails: nothing else recovers a panic in the pool's
// goroutines, and it would end the workflow controller.
func (p *Pool) make(ctx context.Context, c *request) (value any, err error) {
	defer func() {
		if r := recover(); r != nil {
			logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"workflow": c.wfKey, "call": c.id, "r": r, "stack": string(debug.Stack())}).Error(ctx, "Recovered from panic in an actor runtime call")
			p.onPanic(ctx)
			err = fmt.Errorf("the actor runtime call panicked: %v", r)
		}
	}()
	return c.call(ctx, p.rt)
}

// Caller makes the runtime calls of one workflow operation, made through
// the controller's actor pool. Agent makes no call to the runtime, so it is
// answered at once.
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

// Agent returns what the argo-agent of the workflow workflowUID needs.
func (c *Caller) Agent(workflowUID types.UID) actors.AgentSetup {
	return c.pool.rt.Agent(workflowUID)
}

func (c *Caller) Start(caller string, req actors.StartRequest) (actors.StartResult, error) {
	return poolCall(c, req.Actor, opStart, caller, "", "the actor is starting", func(ctx context.Context, rt actors.Runtime) (actors.StartResult, error) {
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
