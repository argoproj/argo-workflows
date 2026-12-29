// Package actoragent is argo-agent's actor listener: it serves the
// workflow's actor steps to the executors in the workflow's Agent
// Substrate actors (package actor is their side of the protocol).
//
// The controller is the only writer of the WorkflowTaskSet: each actor step
// is a template in spec.tasks and an entry in spec.actorDispatch naming the
// actor that runs it, both keyed by the step's node ID. argo-agent reads
// them and never writes the spec. It hands each actor only the tasks
// dispatched to it, in node ID order, creating each step's
// WorkflowTaskResult just before it hands the step out, and writes the step's
// progress and final result there for the executor. A task stays on offer
// until its result is complete, or until it leaves the task set. argo-agent
// keeps no state of its own: after a restart it rebuilds the offer from the
// task set and results.
//
// The controller interrupts a task by taking it out of the task set. The
// actor it was handed to may still write its final result, with what it
// wrote until it stopped: argo-agent recorded that actor on the task's result
// when it handed the task out (common.ActorTaskRecord).
//
// Every request comes through Substrate's egress gateway, which replaces
// its Authorization header with a token naming the actor
// (actor/<atespace>/<name>). argo-agent verifies the token against the
// issuer's keys, for its own per-workflow audience, and drops it from the
// request: argo-agent's own calls to the Kubernetes API carry only
// argo-agent's credentials. It hands a task only to the actor the
// controller recorded for it.
package actoragent
