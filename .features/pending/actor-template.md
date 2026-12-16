Description: Run steps in Agent Substrate actors with actor templates (beta)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 17931

An actor template runs a command or a script in an Agent Substrate actor instead of a pod: a long-lived sandbox that keeps its memory, processes and files from one step to the next.
Steps that name the same `key` run in one actor, one after another, each with its declared output paths cleared of what an earlier step left, `forkFrom` gives a step its own copy of an actor, and an idle actor is suspended so it uses no compute, for example while a workflow waits for approval, though the workflow's argo-agent pod keeps running.
Actor templates are beta and off by default: an administrator enables them by setting `actors.substrate` in the `workflow-controller-configmap`, and without it the workflow controller fails every workflow with an actor template.
An `actors` setting that parses but cannot be used leaves them unavailable and is named in the failure, a reload with such a setting keeps the last good one, and the workflow controller starts and runs pod steps even when Agent Substrate is unreachable.
As for any other key, an unknown key or a value of the wrong type under `actors` stops the workflow controller.
Validation checks every template and workflow field against a policy, so a field an actor step cannot honour is refused rather than ignored.
A retried actor step restarts from a checkpoint of its actor, every actor is deleted when its workflow completes unless `spec.actorGC.strategy: Retain` keeps its keyed actors suspended, and `argo retry` and `argo resubmit --memoized` refuse to run again an actor step they cannot restart.
Actors reach no host outside the cluster except the endpoint of the workflow's artifact repository and the hosts an administrator lists in `actors.substrate.egress`, and an artifact with any other S3 endpoint is refused.
`argo stop`, `argo terminate`, deadlines, `parallelism`, `failFast` and `resourcesDuration` apply to actor steps, which appear in the workflow graph and in `argo get`.
By default each namespace's actors live in the Agent Substrate atespace of the same name; `actors.substrate.atespaces` maps namespaces to other atespaces, with `"*"` and `{{namespace}}`, or lists the only namespaces that may run actor steps.
An administrator picks the Agent Substrate worker pools actors run on with a worker selector, by default and per namespace, and names pools that a workflow or an actor template may pick with the `workflows.argoproj.io/actor-pool` annotation.
S3 artifacts reach an actor by pre-signed URL, so no credential enters it, and raw input artifacts reach it as they are.
`archiveLogs` applies to actor steps, which have no live logs: `argo logs` says how to fetch the archived logs with `argo cp`, and the UI shows them.
`argo get` and the UI's workflow summary list a workflow's actors, and the UI's node panel of an actor step shows its actor.
When Agent Substrate is unreachable or `actors` was removed from the configuration, the `workflows.argoproj.io/actors-abandon: "true"` annotation lets a workflow be deleted without deleting its actors, which a Warning event names.
See the actor templates page of the docs for how they work, how to configure Agent Substrate, and their limitations.
