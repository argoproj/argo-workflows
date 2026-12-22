Description: Run steps in Agent Substrate actors with actor templates (beta)
Authors: [Riccardo Capraro](https://github.com/ricCap), [Alan Clucas](https://github.com/Joibel)
Component: General
Issues: 17931

An actor template runs a command or a script in an Agent Substrate actor instead of a pod: a long-lived sandbox that keeps its memory, processes and files from one step to the next.
Steps that name the same `key` run in one actor, one after another, and `forkFrom` gives a step its own copy of an actor.
Between steps, an actor is suspended and holds no CPU or memory, for example while the workflow waits for an approval, though the workflow's argo-agent pod keeps running.
A retried actor step restarts from a checkpoint of its actor, and `spec.actorGC.strategy: Retain` keeps a workflow's keyed actors, suspended, after it completes.
`argo lint` checks actor templates and `spec.actorGC`, and `status.actors` records each workflow's actors.
Actor steps support S3 artifacts, archived logs, deadlines, `argo stop`, `argo terminate`, `parallelism` and `failFast`, and no credential enters an actor.
An `actors.substrate.egress` rule can have the egress gateway put a key from a Secret in the requests to its host, so a step uses the key without holding it.
Actor templates are beta and off by default: to enable them, set `actors.substrate` in the `workflow-controller-configmap` and prepare each namespace that runs actor steps, as the Configuring Actor Templates page describes.
See the Actor Templates page of the documentation for how actor steps differ from pods.
