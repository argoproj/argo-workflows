# Actor Templates

> v4.2 and after

!!! note "Beta"
    Actor templates are a beta feature.
    They are off by default, and their fields, configuration and behavior may change in incompatible ways in future minor releases.

An actor template runs a command or a script in an [Agent Substrate](https://github.com/agent-substrate/substrate) actor instead of a pod.
An actor is a long-lived sandbox that keeps its memory, its running processes and its files from one step to the next.
Steps that name the same `key` run in one actor, one after another, and find what the earlier ones left.

Use actor templates for agents and other work that builds up state over several steps, for example: plan, wait for approval, then implement, all in one workspace.
An idle actor is suspended and uses no compute, so during a long approval the actor costs only the storage of its snapshot.
The workflow's argo-agent pod keeps running during the wait (see [How actor steps run](#how-actor-steps-run)).
When the next step on a key is ready as the previous one ends, the actor runs it without being suspended in between.
Keep work that does not need shared state on ordinary pods.

To run actor templates on your own machine first, see [Try Actor Templates Locally](actor-template-getting-started.md).

## Requirements

Actor templates need an installation of Agent Substrate v1.1.0 or later that your cluster administrator configures for the workflow controller.
Without `actors.substrate` in the `workflow-controller-configmap`, the workflow controller fails every workflow with an actor template, about a second after it is submitted:

```text
invalid spec: actor templates are not available: the workflow controller has no actor runtime configured (actors.substrate in workflow-controller-configmap)
```

The `actors` key is parsed strictly, with the rest of the `workflow-controller-configmap`.
An unknown key, for example a typo, or a value of the wrong type is a parse error, which stops the workflow controller, at start-up and on a reload, as for any other key.
A setting that parses but cannot be used, for example a missing `actors.substrate.caFile`, does not stop it.
On a reload, the workflow controller logs the error and keeps the last good `actors` configuration, if it has one.
Otherwise, as at start-up, the workflow controller logs the error and keeps running, actor templates are unavailable, and each workflow with an actor template fails with `invalid spec:` and a message that ends with what is wrong, for example `: actors.substrate.caFile is required`.

The workflow controller does not call Agent Substrate when it starts or reads its configuration.
If Agent Substrate is unreachable, pod steps run as usual and actor steps wait in `Pending`, retried with backoff, until Agent Substrate answers or the step's `pendingTimeout` or `timeout` fails it.
The workflow controller calls Agent Substrate from 8 goroutines of its own, never while it looks at a workflow, and makes at most one call at a time for each actor.
While a call is out, the actor step waits in `Pending` with a message such as `the actor is starting`, and the workflow is looked at again as soon as the call returns, so a slow or unreachable Agent Substrate does not hold up the controller's `--workflow-workers` or the workflows without actor steps.
A completed workflow whose actors are still to be deleted or released does not count towards the controller's `parallelism` or `namespaceParallelism`, so it keeps no other workflow from starting.
Most calls that Agent Substrate does not answer, as when its address drops traffic, are given up after `actors.substrate.callTimeout` (default 10s).
`callTimeout` does not bound every call.
A call that resumes an actor is allowed up to 40 seconds, or `callTimeout` if it is longer.
A call that waits for a snapshot to be stored (suspending an actor, taking a checkpoint of it, or forking it) is allowed up to 10 minutes.
If the workflow controller restarts while a call is out, it makes the call again, and Agent Substrate carries on where the first one stopped.

After a call finds Agent Substrate unreachable or finds that it does not answer in time, the workflow controller makes no call to it, for any workflow, for three times `callTimeout` (30s by default).
Then it lets one call through: if Agent Substrate answers, calls resume; if not, the pause doubles, up to ten times the first one (5 minutes by default).
During the pause, actor steps stay `Pending` with a message that starts `not calling the actor runtime for now`, actors of completed workflows are deleted after it, and pod steps are not affected.

## The `actor` template

`actor` is a template type, like `container` or `script`.
Its nodes have the type `Actor`.

| Field | Required | Meaning |
|---|---|---|
| `key` | No | Run in the workflow's actor of that key. Keys are scoped to one workflow. |
| `forkFrom` | No | Start this step's actor as a copy of the actor of that key. With `key`, the copy becomes that key's actor, or the key's actor is reused if it exists. Without `key`, the copy is deleted when the step ends. |
| `image` | When the step has neither `key` nor `forkFrom` | The image the actor is created from, pinned by digest (`name@sha256:<digest>` or `name:tag@sha256:<digest>`). With `key`, the actor is created if it does not exist and reused if it does. Not allowed with `forkFrom`. |
| `resources` | No | The CPU and memory reserved for the actor: limits, else requests, else the default size. Only `cpu` and `memory`, and only with `image`. Applies when the step creates the actor: a step that reuses its key's actor runs at the size the actor was created with. |
| `command` | Yes | The command to run. The image's entry point is not used. |
| `args`, `workingDir` | No | As for a container. |
| `source` | No | A script, saved to a file whose path is the command's last argument, as for a `script` template. |
| `env` | No | Literal values only. `valueFrom` is refused. |

The default size is the same in every namespace: [`actors.limits.default`](workflow-controller-configmap.md#actorlimits), or 1 CPU and 1Gi of memory when that is unset.

An actor's size is a reservation, not a request or limit in the pod sense.
A pod's requests are only a scheduling hint and its limits only cap its use, but an actor's whole size is reserved on its Agent Substrate worker for as long as it runs, whether or not the step uses it.
Agent Substrate does not overcommit workers, so the sizes of the running actors bound how many fit on a worker, and a suspended actor holds none.
The size also caps the actor: on gVisor it covers the whole sandbox, including gVisor's own processes.
Allow about 128Mi of memory and little CPU for the executor in the actor, and size the actor as that plus what its step needs: 250m and 256Mi suit a small shell or Python step.
On gVisor, a Python step in an actor of 256Mi was killed once it had allocated about 200Mi.
An actor larger than every worker that its worker selector picks fails its step at once, with a message that names its size, instead of waiting for room.

How a step finds its actor:

| Step has | Actor exists | Result |
|---|---|---|
| `key`, `image` | No | Creates the actor from `image`. |
| `key`, `image` | Yes | Reuses it. `image` must equal the actor's image, or the node errors. |
| `key` | Yes | Reuses it. |
| `key` | Never created | The node errors with `actor key "s" does not exist: no step has created it`. |
| `key` | Ran and is now gone | The node errors with `actor key "s" has run and is now missing; it is not created again`. |
| `key`, `forkFrom` | No | Creates a copy of the source as the actor of `key`. |
| `forkFrom` | - | A one-off copy, deleted when the step ends. |
| `image` | - | A one-off actor, deleted when the step ends. |

A fork copies the source as it was when it was last idle, and what the copy does never changes the source.
The node is `Pending` while the source is busy.

### Variables

These [variables](variables.md) have a value of their own in an actor template, or don't work in one:

* `{{node.taskName}}` is the name of this attempt of the step: the name its pod would have had.
  It works in `command`, `args`, `workingDir`, `source`, `env` and artifact keys.
  The workflow controller reads the other fields before it sets this variable, so don't use it there: in `key`, for example, it stays as written.
* `{{pod.name}}` is refused, because an actor step has no pod: use `{{node.taskName}}`.
  Only the key format of the artifact repository can use it, where it has the value of `{{node.taskName}}`.
* `{{retries}}` is the number of the attempt, from 0, and `{{lastRetry.exitCode}}`, `{{lastRetry.status}}`, `{{lastRetry.duration}}` and `{{lastRetry.message}}` describe the attempt before it, when the template has a `retryStrategy`.
* `{{inputs.artifacts.<name>.path}}`, `{{outputs.artifacts.<name>.path}}` and `{{outputs.parameters.<name>.path}}` are the paths in the actor.

An actor template's `metrics` can use neither `{{pod.name}}` nor `{{node.taskName}}`.
`{{pod.name}}` in a metric is refused at submit.
A metric with `{{node.taskName}}` is accepted but not emitted, and the workflow gets a `MetricsError` condition that says `failed to resolve {{node.taskName}}`.

### Ordering

Steps in one actor run one at a time, so the DAG or steps must order each step that uses a key after the step that last used that key's actor:

* A step that reuses or creates key `k`, or forks from `k`, must have the step that last used `k`'s actor as an ancestor, as an earlier attempt of the same retry, or be in the workflow's exit handler while the earlier step is not.
* Forks of one key may run at the same time.

Otherwise the node fails with a message that names the earlier step, and is not retried.
For this reason a loop (`withItems`, `withParam`, `withSequence`) over steps that reuse one key fails: give each item its own key, fork from the key, or loop inside one step.
Before a step runs, its actor's executor removes whatever an earlier step in the actor left at the step's declared output paths, `outputs.parameters[].valueFrom.path` and `outputs.artifacts[].path`, so a step never reports an earlier step's output as its own.
Steps on one key may therefore write their outputs to the same path, but a step must not declare as an output a file or directory it needs to read: read it from another path, or pass it as an input.
A declared output path must be absolute, and must not be `/argo-tasks`, where the actor's executor keeps its own files, or a directory that holds it.

An input artifact replaces whatever is at its path, a file or a whole directory, whether it came from the image or from an earlier step.
What was there stays until the artifact has been downloaded.
So don't load an artifact over a directory whose other files the step needs: give it a path of its own.
An input artifact's path must be absolute, and must not be `/`, overlap `/argo-tasks`, or hold the executor's own files: otherwise the step errors.

### Actor lifetime

`spec.actorGC.strategy` says what happens to the workflow's keyed actors when it completes:

| Strategy | Keyed actors at completion |
|---|---|
| `OnWorkflowCompletion` (default) | Deleted, without a snapshot of what the last step left. |
| `Retain` | Suspended, so they use storage only, and released: `status.actors` records them as `Released`, and the workflow controller never touches them again. |

An actor without a key is deleted when its step ends, whatever the strategy.
A workflow is not deleted until its actors are deleted or released: the workflow controller adds the `workflows.argoproj.io/actors` finalizer and removes it once it is done with them.
If Agent Substrate is unreachable or answers a deletion with an error worth retrying, the finalizer stays, and the workflow controller logs a warning and tries again later, every 30 seconds while Agent Substrate is unreachable.
If Agent Substrate refuses a deletion, `actors` is removed from the configuration, the workflow's namespace is now mapped to another atespace than the one its actors were created in, or the workflow's spec cannot be resolved, for example because the configuration now requires a `workflowTemplateRef` that the workflow does not have, the finalizer stays and the workflow also gets an `ActorCleanupBlocked` Warning event.

To give up on the actors, annotate the workflow:

```bash
kubectl annotate workflow my-workflow workflows.argoproj.io/actors-abandon=true
```

The workflow controller then removes the finalizer without calling Agent Substrate, leaves the actors as they are, and records an `ActorsAbandoned` Warning event on the workflow that names them as `<atespace>/<name>`, so you can delete them through Agent Substrate, for example with `kubectl ate delete actor`.
The event names up to 15 actors.
`status.actors` keeps every record as it was, so the rest are the ones not `Deleted` or `Released` there.
On a workflow that is still running, the annotation takes effect once the workflow has completed or is being deleted: until then, its actor steps run as usual, and at completion its actors are left instead of deleted or released.
If the workflow controller cannot act on the annotation, for example because it is not running, remove the finalizer by hand as a last resort.
First find its index in the workflow's finalizers:

```bash
kubectl get workflow my-workflow -o jsonpath='{.metadata.finalizers}'
```

Then remove it, here at index 0; the `test` operation makes the patch fail if another finalizer is at that index:

```bash
kubectl patch workflow my-workflow --type json -p '[{"op": "test", "path": "/metadata/finalizers/0", "value": "workflows.argoproj.io/actors"}, {"op": "remove", "path": "/metadata/finalizers/0"}]'
```

Removing the finalizer by hand leaves the workflow's actors in Agent Substrate: delete them there, for example with `kubectl ate delete actor`.

If you roll the workflow controller back to a version without actor templates, it never removes the `workflows.argoproj.io/actors` finalizer.
Before the rollback, delete the workflows that ran actor steps, or let them complete, and wait until their finalizers are gone.
After the rollback, a workflow that still has the finalizer cannot be deleted until you remove it by hand, as above.

An actor whose step was stopped is deleted or suspended once the step has stopped, at most 60 seconds later.
Under `Retain`, an actor that crashed cannot be suspended, and is released as it is, with state `Crashed`.
You can go on using a released actor through Agent Substrate, for example with `kubectl ate proxy`, which resumes it; deleting it is up to you, for example with `kubectl ate delete actor`.

```yaml
spec:
  actorGC:
    strategy: Retain
```

`status.actors` lists the actors the workflow is responsible for, each recorded before it is started, with its `scope` (the runtime's isolation scope: an atespace on Agent Substrate), `image`, `resources`, `stepCount`, and `lastNodeID`, the node that last used it.

A keyed actor's record stays after the actor is deleted, with state `Deleted`, so a later step with the same key knows what came before.
A one-off actor's record (a step with neither `key` nor `forkFrom`, or a `forkFrom` without `key`) is dropped once the actor is deleted; its name stays on the step's node, in `actorTask.actorName`.

`argo get` prints the actors in an `Actors:` section, with each one's name, key, state, scope, step count and last node, and the UI shows them in the workflow summary.
The UI's node panel of an actor step shows its actor's name, and its key when the actor has one, and says that the step has no live logs, pointing to its archived logs when it has them.

## Examples

Plan, approve and implement in one actor.
This is an abridged version of [`actor-plan-approve-implement.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-plan-approve-implement.yaml), without its parameter, `resources` and output:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: plan-approve-implement-
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: plan
        template: plan
    - - name: approve
        template: approve
    - - name: implement
        template: implement
  - name: plan
    actor:
      key: session
      image: golang:1.27@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb
      command: [sh]
      source: |
        set -e
        # git does not read SSL_CERT_FILE, which holds the egress gateway's CA.
        export GIT_SSL_CAINFO="$SSL_CERT_FILE"
        git clone --depth 1 --branch v1.9.3 https://github.com/sirupsen/logrus /work/src
        cd /work/src
        go get github.com/stretchr/testify@v1.9.0 && go mod tidy
        git diff
  - name: approve
    suspend: {}
  - name: implement
    actor:
      key: session
      workingDir: /work/src
      command: [sh]
      source: |
        set -e
        go test ./...
        git -c user.name=argo -c user.email=argo@example.com commit -am "upgrade testify"
```

The actor is suspended while the workflow waits at `approve`, and resumed for `implement`, which finds the uncommitted change and the module cache that `plan` left.

The other examples are runnable too:

* [`actor-warm-ci.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-warm-ci.yaml) builds a Go repository once, then tests its packages in parallel forks of the warm actor.
* [`actor-retry-from-checkpoint.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-retry-from-checkpoint.yaml) fails a first attempt after it has changed the actor's files, and the retry finds them reverted.
* [`actor-egress.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-egress.yaml) runs code in an actor that can reach only a host that [`actors.substrate.egress`](#configuring-agent-substrate) allows.
* [`actor-agent.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-agent.yaml) asks a model for a draft, waits for a person's feedback, then revises in the same conversation, with the API key kept out of the actor.

Actors reach no host outside the cluster except the endpoint of the workflow's artifact repository and the hosts in `actors.substrate.egress`, so each example that needs some of those lists them at its top.

With an agent in the image, the same patterns run an agent instead of a script.
In these snippets `my-org/...` stands for your own images.
An agent proposes a fix, and applies it in the same actor, with its memory, once a person approves:

```yaml
- name: propose
  actor:
    key: ops
    image: my-org/ops-agent@sha256:<digest>
    command: [sh, -c, "agent ask 'Diagnose the failing deployment and propose a fix.'"]
- name: approve
  suspend: {}
- name: apply
  actor:
    key: ops
    command: [sh, -c, "agent ask 'Approved. Apply your fix.'"]
```

An agent studies a codebase once, then forks into copies that each try a different approach:

```yaml
- name: study
  actor:
    key: repo
    image: my-org/coding-agent@sha256:<digest>
    command: [sh, -c, "GIT_SSL_CAINFO=$SSL_CERT_FILE git clone https://github.com/my-org/app /work/repo && agent ask 'Study /work/repo and its failing test.'"]
- name: attempt
  inputs:
    parameters:
    - name: approach
  actor:
    forkFrom: repo
    command: [sh, -c, "agent ask 'Fix it. Goal: {{inputs.parameters.approach}}.'"]
```

## Retries

A retried actor step restarts from the state its actor had before the first attempt.
If a step with a `retryStrategy` runs in an existing keyed actor, the actor is checkpointed before the first attempt, and each failed attempt reverts the actor to that checkpoint before the next attempt.
After the last failed attempt the actor is left reverted.
A step without `key` has no checkpoint: each attempt gets a new actor.
If the step created its key's actor, that actor has no checkpoint either: it is deleted after each failed attempt, and the next attempt creates it again.
After the last failed attempt the key reads as never created: a later step on that key without `image` fails, and one with `image` creates the actor again.
`retryStrategy` decides whether and when there is another attempt, as for pods, including `limit: 0`.

The next attempt starts once the workflow controller has removed the failed attempt's entry from the WorkflowTaskSet.
If it can't, the node stays `Pending` with a message that starts `waiting for the previous attempt's task to leave the task set`, and the controller tries again every two seconds.
The message ends with the error if it needs fixing, such as a controller role of your own without `patch` on `workflowtasksets/status`.
If `actors` is removed from the configuration, or the namespace is no longer mapped to the actor's atespace, before the actor is restored, the step ends without another attempt and its message says why.

An actor that dies while its step runs, for example out of memory, is a crash: the node errors with `actor crashed: <reason>`.
Without an `expression`, the default `retryPolicy` is `OnFailure`, which does not retry an error; set `retryPolicy: Always` or `OnError` to retry after a crash.
With an `expression`, the default is `Always`, so the `expression` decides.

A step without a `retryStrategy` has no checkpoint.
A later step on the same key, through `depends: x.Failed`, `continueOn` or an exit handler, sees the actor as the failure left it.
`argo retry` and `argo resubmit --memoized` refuse to run a step with `key` or `forkFrom` again; use `argo resubmit`.

## Field policy

Every field that reaches an actor step either works as for a pod, has a documented actor meaning, or is refused with a message naming it.
Most refusals are at submit.
Some come later: what depends on the `actors` configuration when the workflow starts (see below), a non-S3 artifact repository at the workflow's first reconcile, and S3 settings argo-agent cannot sign URLs for when it hands the step out, which errors the node.

| Field | Actor step |
|---|---|
| `inputs.parameters`, `outputs.parameters` (`valueFrom.path`), `outputs.result`, `outputs.exitCode`, `synchronization`, `pendingTimeout` | As for a pod. |
| `metrics` | As for a pod, but without `{{pod.name}}` and `{{node.taskName}}` (see [Variables](#variables)). |
| `inputs.artifacts`, `outputs.artifacts`, `archiveLocation` | S3 by pre-signed URL, so no credential enters the actor, and raw input artifacts, whose data is in the workflow. A literal location of another kind, including a raw output, is refused at submit, and an artifact repository of another kind at the workflow's first reconcile. An S3 endpoint that is neither the artifact repository's nor a host in `actors.substrate.egress` is refused, and S3 settings a pre-signed URL cannot honour (see [Limitations](#limitations)) error the node when argo-agent hands the step out. |
| `archiveLogs` on the template, in `spec`, or in the artifact repository | As for a pod: the step's log is archived as its `main-logs` artifact, S3 only, by pre-signed URL. |
| `timeout`, `activeDeadlineSeconds`, `spec.activeDeadlineSeconds`, `retryStrategy.backoff.maxDuration` | The earliest is sent with the step as one deadline. The step's processes are stopped at the deadline, and killed 30 seconds later. Time spent `Pending` counts towards `timeout`. |
| `retryStrategy` | As for a pod, except `affinity`, which is refused. Each retry restarts from the state before the first attempt (see [Retries](#retries)). |
| `argo stop`, `argo terminate`, or a `Stop` or `Terminate` [WorkflowAction](workflow-actions.md) | As for a pod, the node fails at once, and the workflow completes once the step has reported its last outputs and log, or after 60 seconds. `argo stop` interrupts actor steps other than exit handlers, and `argo terminate` all of them. The actor stays busy until its step stops, at most 60 seconds, before a later step, such as an exit handler, runs in it. |
| `spec.parallelism` | An actor step counts from when its actor is created or claimed for it, so `parallelism` bounds the running actors. |
| Template `parallelism` on steps and DAG templates | An actor step counts while its node is `Pending` or `Running`, as a pod step does. |
| `daemon`, `sidecars`, `initContainers`, `volumes`, `podSpecPatch`, `nodeSelector`, `affinity`, `tolerations`, `securityContext`, `serviceAccountName`, `executor`, `metadata` and the other pod fields of the template | Refused: an actor has no pod. |
| `automountServiceAccountToken` | Only `false`: no token enters the actor. |
| `memoize` | Refused. |
| `spec.templateDefaults.actor` | Refused: set actor fields on each template. In the controller's `workflowDefaults` it is ignored, with an error in the controller log and a Warning event on its ConfigMap. |
| Pod fields of `spec.templateDefaults`, or of `templateDefaults` in the controller's `workflowDefaults`, for example `nodeSelector` | Skipped for actor templates: they apply to the workflow's other templates. |
| Pod fields of the workflow spec, for example `spec.nodeSelector` or `spec.podGC` | Apply to pod steps and to the workflow's argo-agent pod only. |

An actor step's `resourcesDuration` is calculated from its actor's size: see [Resource Duration](resource-duration.md#actor-steps).

`argo lint` runs the checks that need no configuration.
The checks against the `actors` configuration, that the namespace is mapped to an atespace, that `resources` are within the namespace's `actors.limits`, and that the `workflows.argoproj.io/actor-pool` annotation names a worker pool the namespace may pick, run in the workflow controller when the workflow starts, and fail the workflow.
Unknown fields in an actor template are refused there too, also in the WorkflowTemplates and ClusterWorkflowTemplates the workflow references.

## Logs

Actor steps have no live logs, but their logs can be [archived](configure-archive-logs.md) as a pod's are.
`archiveLogs` on the template, in `spec` or in the artifact repository decides, with the same precedence as for pods.
The step's stdout and stderr, combined, are saved as the node's `main-logs` artifact, at the key a pod's would have, once the step ends, also when it fails or reaches the template's `timeout` or `activeDeadlineSeconds`.
The executor in the actor saves them through a pre-signed URL from argo-agent, as for output artifacts, so log archiving needs an S3 artifact repository.

The UI offers a finished actor step's archived logs from its node panel and in the logs view.
`argo logs` and the log API don't stream them: for each actor step they print a notice instead of an empty stream, saying how to fetch the archived log, for example:

```text
logs of actor step "plan" are not available live: actor steps run in no pod; fetch its archived logs with `argo cp -n argo my-wf . --node-id my-wf-1234 --artifact-name main-logs`
```

Before the step ends the notice says its logs are archived when it finishes, if log archiving is enabled, and for a finished step without archived logs that it has none.
`argo cp` downloads through the Argo Server, so it fails when the CLI talks to Kubernetes directly, without one.

Agent Substrate copies each actor's output into the log of the worker pod it runs on, where your cluster's log pipeline may collect it.
That output is not redacted, so don't print secrets in actor steps.

## How actor steps run

Each workflow with actor steps gets an argo-agent pod, as for HTTP templates, which also serves the workflow's actors.
With `disableAgentPodCreation` set in the workflow controller's ConfigMap, the controller creates no argo-agent pod, so actor steps fail at once and say so.
A new actor is created, or forked, while argo-agent starts, so Agent Substrate's first snapshot of a new image overlaps the pod's start, and is resumed once argo-agent is ready.
`argoexec`, from `actors.substrate.executorImage` or else the workflow controller's executor image, runs in every actor and pulls the actor's steps from argo-agent through Agent Substrate's egress gateway, which attaches a signed actor identity to each request.
argo-agent hands a step only to the actor it was meant for, in the atespace recorded for it, and keeps only the outputs the template declares.
Actors reach argo-agent through the namespace's headless Service `argo-agents`, which the workflow controller creates the first time an actor step runs in the namespace, and never changes or deletes.
argo-agent keeps running while the workflow waits, for example at an approval, and until the workflow's actors are deleted.

### Security of the actor port

argo-agent accepts on its actor port only actor tokens, which are short-lived, scoped to one workflow, and checked against the atespace recorded for the step.
From Agent Substrate v1.1.0, workers can send traffic only to the egress gateway and to DNS, so actors reach argo-agent only through the gateway.
The hop from the gateway to argo-agent is plain HTTP inside the cluster.
If you want more, and your CNI enforces NetworkPolicy, admit only your egress gateway to argo-agent's actor port, 8080, in each namespace mapped to an atespace.
For example, this NetworkPolicy admits Agent Substrate's default egress gateway; its namespace and pod labels depend on the gateway you install:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: argo-agents
spec:
  podSelector:
    matchLabels:
      workflows.argoproj.io/actor-agent: "true"
  policyTypes:
    - Ingress
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: ate-system
          podSelector:
            matchLabels:
              app: atenet-egress
      ports:
        - port: 8080
          protocol: TCP
```

## Configuring Agent Substrate

These steps are for the cluster administrator.
Every key is described in the [`workflow-controller-configmap` reference](workflow-controller-configmap.md#actorsconfig).

1. Use a Kubernetes version that Agent Substrate v1.1.0 supports and that serves the ClusterTrustBundle and PodCertificateRequest APIs.
   Kubernetes 1.37 and later serve both at `certificates.k8s.io/v1`.
   Kubernetes 1.35 and 1.36 have them only at `certificates.k8s.io/v1beta1`, which you must turn on.
   There, enable the `ClusterTrustBundle`, `ClusterTrustBundleProjection` and `PodCertificateRequest` feature gates on the API server, the controller manager and the kubelets, and start the API server with `--runtime-config=certificates.k8s.io/v1beta1=true`.
2. Install Agent Substrate v1.1.0 or later with its egress gateway and identity provider.
   Create an atespace for each namespace whose workflows may run actor steps, and make the workflow controller's ServiceAccount an `editor` of it in the atespace's access policy.
   By default each namespace's actors live in the atespace of the same name; see [Atespaces](#atespaces) to map them otherwise.
   Don't share an atespace with another user of the same Agent Substrate: Agent Substrate does not isolate the actors of one atespace from each other.
   Never reuse the name of a deleted atespace.
   The namespaces need no manifest of their own: the workflow controller creates the headless Service `argo-agents` in each namespace itself, with `get` and `create` on Services from its install manifest; without those permissions, actor steps fail and say so.
3. Label the workflow controller's namespace `ate.dev/api-access=true`, so that Agent Substrate admits the controller to its control API.
4. Give the workflow controller Deployment a projected ServiceAccount token with audience `api.ate-system.svc`, and the trust bundle of Agent Substrate's control API, as a projected `ClusterTrustBundle` of signer `servicedns.podcert.ate.dev/identity` with the label `podcert.ate.dev/canarying: live`.
   The workflow controller also gives argo-agent pods the issuer's trust bundle this way.
5. Push the `argoexec` image to a registry Agent Substrate can pull from, and pin it by digest in `actors.substrate.executorImage`.
   Without `executorImage`, actors use the workflow controller's executor image (`--executor-image`), which must then be pinned by digest; otherwise actor templates are unavailable, and the node's message says why.
   The image is used as given: tags are not resolved to digests.
6. Set `actors` in the `workflow-controller-configmap`:

    ```yaml
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: workflow-controller-configmap
    data:
      actors: |
        substrate:
          address: api.ate-system.svc:443
          caFile: /var/run/ate/trust-bundle.pem
          tokenFile: /var/run/secrets/ate/token
          issuer:
            url: https://idp.ate-system.svc
            trustBundle:
              signerName: servicedns.podcert.ate.dev/identity
          executorImage: quay.io/argoproj/argoexec:v4.2.0@sha256:<digest>
    ```

    The workflow controller applies a changed `actors` key without a restart.
    A changed key that parses but cannot be used is not applied: the controller keeps the last good one, logs an error, and records a Warning event on its ConfigMap.
    A changed key that does not parse, for example with an unknown key, stops the workflow controller, as for any other key.

### Upgrading Argo Workflows

When you upgrade Argo Workflows from a version without actor templates, update its CRDs before the workflow controller, or together with it.
Helm does not update the CRDs in a chart's `crds` directory on `helm upgrade`, so apply them yourself if your chart keeps them there.
With older CRDs, the Kubernetes API server drops the fields it does not know, such as a WorkflowTaskSet's `spec.actorDispatch`, without which argo-agent hands no step to an actor.

### Upgrading Agent Substrate

Upgrade Agent Substrate to v1.1.0 or later before you turn actor templates on, or, if they are on, before you upgrade Argo Workflows: the workflow controller sends requests that Agent Substrate v1.0 refuses.
Follow Agent Substrate's [upgrade guide](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/guides/upgrade.md).
While Agent Substrate's control plane rolls from v1.0 to v1.1, actor steps can fail.
An actor suspended before an in-place upgrade of Agent Substrate can resume with its files but without its memory and running processes, and Argo Workflows cannot detect it.
Let workflows with actor steps finish, or stop them, before you upgrade Agent Substrate in place.

### Atespaces

`actors.substrate.atespaces` maps each namespace whose workflows may run actor steps to the atespace its actors live in.
The `"*"` key maps every namespace not listed, and `{{namespace}}` in an atespace is replaced by the namespace's name; an entry for a namespace wins over `"*"`.
Unset, it is `"*": "{{namespace}}"`: every namespace may run actor steps, in the atespace of the same name, which must exist.
To let only some namespaces run actor steps, list them without `"*"`:

```yaml
actors: |
  substrate:
    atespaces:
      "*": argo-{{namespace}}   # every other namespace, in argo-<namespace>
      team-a: team-a-2026       # in place of argo-team-a
```

Each namespace is a tenant, with its own atespace, unless several are mapped to one.
Agent Substrate forbids reusing the name of a deleted atespace, so when you delete a namespace and create it again, map it to a new atespace name, as `team-a` above.
An atespace must never be shared with another user of the same Agent Substrate.
kagent, for example, also names its atespaces after namespaces: if it uses the same Agent Substrate, map your namespaces to names it does not use, for example with `"*": argo-{{namespace}}`.
A namespace whose atespace name would not be a valid DNS label, for example longer than 63 characters, fails its actor steps.

### Worker pools

Agent Substrate runs actors on its worker pools.
Without a worker selector, an actor runs on any worker pool Agent Substrate offers its atespace.
`actors.substrate.workerSelector` selects, by label, the worker pools every actor runs on, and `actors.substrate.namespaces.<namespace>.workerSelector` replaces it for one namespace.
`actors.substrate.workerPools` names worker pools that workflows may pick, each with its worker selector, and optionally the only namespaces that may pick it:

```yaml
actors: |
  substrate:
    workerSelector:
      workload: argo
    namespaces:
      team-a:
        workerSelector:
          workload: team-a
    workerPools:
      large:
        workerSelector:
          workload: argo
          size: large
      gpu:
        workerSelector:
          gpu: "true"
        namespaces: [ml]
```

A workflow picks a named pool for its actors with the `workflows.argoproj.io/actor-pool` annotation, on the workflow, or on an actor template, which wins over the workflow's:

```yaml
metadata:
  annotations:
    workflows.argoproj.io/actor-pool: large
spec:
  templates:
  - name: train
    annotations:
      workflows.argoproj.io/actor-pool: gpu
    actor:
      image: python:3.13@sha256:<digest>
      command: [python3]
      source: print("training")
```

A pool that is not in `workerPools`, or that the workflow's namespace may not pick, fails the workflow when it starts, or, if the annotation is templated, the step that would create the actor.
An actor stays on the worker pool it was created on: the annotation of a later step on its `key` changes nothing, and a fork runs where its source's template says.

### RBAC

* The workflow controller needs `get` and `create` on Services in the workflow namespaces, to create the `argo-agents` Service, and `create` on Events in the workflow namespaces and in its own namespace, which the install manifests grant.
  It also needs `patch` on `workflowtasksets/status`, which they grant too: without it, a finished step's entry is not removed from the WorkflowTaskSet, and a retry stays `Pending`.
* argo-agent runs as the workflow's ServiceAccount, which needs the [agent role](https://github.com/argoproj/argo-workflows/blob/main/manifests/quick-start/base/agent-role.yaml): `get`, `list` and `watch` on WorkflowTaskSets, `create`, `get`, `list`, `watch` and `patch` on WorkflowTaskResults, and `get` on the Secret that holds the artifact repository's S3 access keys.

### Egress

To let actors reach hosts outside the cluster other than the artifact repository's endpoint, for example a model's API, list them in `actors.substrate.egress`.
Agent Substrate's credential provider needs `get` on the Secrets those rules name, and a grant from each atespace to the namespaces whose Secrets it may read; without it every such request fails with `PermissionDenied`.

An egress rule's `credential` puts a key of a Secret in the workflow's namespace in a request header on its way out, so the credential never enters the actor:

```yaml
actors: |
  substrate:
    egress:
    - host: api.anthropic.com
      credential:
        header: x-api-key        # default Authorization
        secretKeyRef: {name: anthropic, key: api-key}
    - host: openrouter.ai
      credential:
        prefix: "Bearer "
        secretKeyRef: {name: openrouter, key: key}
```

`secretKeyRef.optional: true` is refused: the credential is required.

The gateway replaces the header only in a request that already carries it; it never adds one.
Code in the actor must therefore send the header with a placeholder value, for example `Authorization: Bearer placeholder`, or `x-api-key: placeholder` for the rule above.
A request without the header goes out with no credential.

The gateway intercepts the TLS connections that egress rules allow, so programs in the actor must trust its certificate authority.
`SSL_CERT_FILE` points at a bundle that holds it and the public ones, which Go, Python's standard library and OpenSSL's defaults read.
Programs that don't read it need their own setting, for example `GIT_SSL_CAINFO="$SSL_CERT_FILE"` for git, `REQUESTS_CA_BUNDLE` for Python's `requests`, or `NODE_EXTRA_CA_CERTS` for Node.js.

### Requeue time

An actor step learns it has finished from its WorkflowTaskResult.
Set the [`COMPLETED_REQUEUE_TIME_MS`](environment-variables.md#completed_requeue_time_ms) environment variable on the workflow controller, so the workflow moves on soon after a step finishes instead of at its next requeue, up to `DEFAULT_REQUEUE_TIME` (10 seconds) later.

## Limitations

Artifacts:

* S3 only, with access keys in a Secret that the workflow's ServiceAccount can read, apart from raw input artifacts, which need no artifact repository.
  IRSA, workload identity, `useSDKCreds`, `roleARN`, `caSecret`, encryption, `createBucketIfNotPresent`, and `archive: none` (directory) artifacts error the node when argo-agent hands the step out, since a pre-signed URL is one object.
* An actor reaches only the S3 endpoint of the workflow's artifact repository, at the same host and port, and the hosts in `actors.substrate.egress`: an artifact with any other S3 endpoint is refused.
  An S3 host listed in `actors.substrate.egress`, which can be the artifact repository's, is reached through the egress gateway's HTTPS rule: on port 443 only, without `insecure: true`, and not if the rule puts a credential in the `Authorization` header.
  An artifact at the artifact repository's endpoint must have the same `insecure` setting as the repository.
* An S3 store needs `endpoint`, as for pods: an artifact repository without one errors the workflow at its first reconcile, and an S3 location without one errors the node when argo-agent hands the step out.
  For AWS, set the regional endpoint of the bucket's region, `s3.<region>.amazonaws.com`, or a FIPS or PrivateLink endpoint.
  argo-agent signs each URL for the bucket's regional host, and the artifact repository's egress rule admits only its endpoint's host.
  So the global `s3.amazonaws.com`, `s3-external-1.amazonaws.com`, `s3-<region>.amazonaws.com`, `s3.dualstack.<region>.amazonaws.com`, and another region's endpoint are refused, as a missing endpoint is.
  So is an AWS endpoint with a port other than its scheme's default.
  A region that argo-agent's S3 client does not know, such as a China region, errors the node when argo-agent hands the step out.
* At most 5GB per output artifact.
* Outputs are signed when the step is handed out, so a step that runs longer than `actors.signedURLLifetime` (default 6h) or its deadline cannot save its outputs.
  Outputs and the archived log have 30 more seconds after the deadline and grace period, so what a step killed at its deadline left is saved.
* Only declared outputs are kept.
* A step whose result is too large for a Kubernetes object, for example because of a large output parameter or `outputs.result`, errors, or stays `Failed` if its command failed, and keeps only its exit code: save large outputs as artifacts.
* The artifact repository's endpoint becomes an egress host of the actor, chosen by whoever can write artifact repository ConfigMaps in the namespace.
* An actor resolves the endpoint through Agent Substrate's egress gateway, not the namespace's DNS search path: an in-cluster store needs its full name, for example `minio.argo.svc.cluster.local:9000`, not `minio:9000`.

Egress and security:

* An actor's egress is fixed when it first runs; a later step cannot add a host or an artifact store.
* The rules of `actors.substrate.egress` are HTTPS on port 443, with an optional credential from a Secret in a header.
* The gateway to argo-agent hop is plain HTTP.
* The workflow controller configures no OpenTelemetry exporter in an actor, so the executor's [traces](tracing.md) of actor steps are not exported.
* Worker selectors are the only placement Agent Substrate offers: there are no node selectors, tolerations or affinity for actors.
* Any pod creator in a mapped namespace can pose as an argo-agent: the namespace is the tenant boundary.
  Unless `actors.substrate.atespaces` lists the namespaces, every namespace is mapped.
* Agent Substrate copies each actor's output into the log of the worker pod it runs on, without redacting secrets.

Ordering, retries and forks:

* Steps in one actor run one at a time, and must be ordered.
* A step's declared output paths are cleared before it runs, including a file from the image and a directory with everything an earlier step put in it.
* A step that reuses a key, unordered with an earlier fork of that key, is not refused: what the fork copied depends on timing.
  A retried fork copies its source as it is when the retry starts.
* A retry always restarts from the state before the first attempt.
  A step with a `retryStrategy` that runs in an existing keyed actor pays for a checkpoint even when no attempt fails.
* A step that runs after a failed step on the same key sees the actor as the failure left it.
* `argo retry` and `argo resubmit --memoized` refuse to run a step with `key` or `forkFrom` again.
  As `argo retry` always runs the exit handler again, it also refuses a workflow whose exit handler ran such a step.
* Every actor is deleted when the workflow completes, unless `actorGC` is `Retain`.

Released actors (`actorGC` `Retain`):

* Nothing deletes a released actor: delete it through Agent Substrate when you are done with it.
* Nothing limits how many released actors there are, and their snapshots take storage until they are deleted.
* No other workflow can reuse a released actor: its egress is fixed when it first ran, and its identity names the workflow that created it.
* A released actor created by a fork keeps the Agent Substrate tag it was forked from; delete the tag after the actor.

Stop, deadlines and failures:

* A workflow that is stopped, terminated or past its deadline waits at most 60 seconds for the last outputs and archived log of each running actor step.
  If the step reports later, or its actor has crashed, they are lost: files it saved to the artifact repository are not recorded on the node, and artifact GC does not delete them.
* When the actor or its executor crashes, the step's log is not archived: its output is only in the log of the Agent Substrate worker pod.
* Time spent `Pending`, including about 16 seconds for Agent Substrate's first snapshot of a new image, counts towards `timeout`.
* If argo-agent restarts while a step runs and the executor cannot report the step's result, the node fails 60 seconds after its deadline, or, with no deadline, waits for `argo stop` or `argo terminate`.
* A crash is noticed within 10 seconds.
* A workflow with actors cannot be deleted while Agent Substrate is unreachable, or while its namespace is mapped to another atespace than its actors', unless it is annotated `workflows.argoproj.io/actors-abandon: "true"`, which leaves its actors in Agent Substrate.

Scale:

* Every actor step takes at least one second.
* Each running actor is polled for a crash every 10 seconds, one Agent Substrate call each.
* The workflow controller makes at most 8 calls to Agent Substrate at once, for all workflows, so with a slow Agent Substrate, for example one slow to resume actors, actor steps start more slowly; workflows without actor steps are not delayed.
* The WorkflowTaskSet holds the template of each step in flight and is not offloaded.
  A step whose template would make it exceed the Kubernetes object size limit errors (see [WorkflowTaskSet Size Limit](http-template.md#workflowtaskset-size-limit)), so bound a wide fan-out of actor steps with `parallelism`.
* `status.actors` is not offloaded; a workflow with thousands of keys can outgrow its status.
* argo-agent runs, and costs a pod, while the workflow waits, for example at an approval.
* Snapshot storage, priority and GPUs are not governed by Argo.

Install:

* The workflow controller needs `get` and `create` on Services, to create the headless Service `argo-agents` in each namespace that runs actor steps, and `patch` on `workflowtasksets/status`.
* A CronWorkflow with actor steps is accepted when no runtime is configured; each run then fails.
