// Package actor is `argoexec actor`, the executor inside an Agent Substrate
// actor, and the HTTP protocol it speaks with the workflow's argo-agent.
//
// The executor pulls tasks: nothing sends a request into the actor. It
// long-polls argo-agent for its next task, runs each through
// executor.ActorRole, long-polls for the task's interruption while it runs,
// and writes the task's result and progress through argo-agent, which
// writes the task's WorkflowTaskResult. Substrate's egress gateway carries
// every request and replaces its Authorization header with a token naming
// the actor, so the executor sends only a placeholder.
package actor
