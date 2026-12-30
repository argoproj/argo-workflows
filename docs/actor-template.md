# Actor Templates

> v4.2 and after

!!! note "Beta"
    Actor templates are a beta feature.
    They are off by default, and their fields, configuration and behavior may change in incompatible ways in future minor releases.

An actor template runs a command or a script in an [Agent Substrate](https://github.com/agent-substrate/substrate) actor instead of a pod.
An actor is a long-lived sandbox that keeps its memory, its running processes and its files from one step to the next.
Steps that name the same `key` run in one actor, one after another, and find what the earlier ones left.

On this page, an *actor step* is a step of a steps template, or a task of a DAG template, whose template is an actor template.
Its node has the type `Actor`.

Use actor templates for agents and other work that builds up state over several steps, for example: plan, wait for approval, then implement, all in one workspace.
Between its steps, an actor is suspended: it holds no CPU or memory, only the storage of its snapshot.
The workflow's argo-agent pod keeps running for as long as the workflow has actors, also while it waits for an approval, so a waiting workflow still costs one pod.
Keep work that does not need shared state on ordinary pods.

To run actor templates on your own machine first, see [Try Actor Templates Locally](actor-template-getting-started.md).
To set them up for a cluster, see [Configuring Actor Templates](configure-actor-templates.md).

## Before you start

Actor templates need Agent Substrate, which your cluster administrator configures for the workflow controller.
Until then, `argo lint` and the Argo Server accept a workflow with an actor template, but the workflow controller fails it when it starts:

```text
invalid spec: actor templates are not available: the workflow controller has no actor runtime (actors.substrate in workflow-controller-configmap)
```

Actors run in the Agent Substrate atespace of the same name as the workflow's namespace.
Your administrator prepares each namespace that runs actor steps.

## The `actor` template

`actor` is a template type, like `container` or `script`.

| Field | Required | Meaning |
|---|---|---|
| `key` | No | Run in the workflow's actor of that key. See [How a step finds its actor](#how-a-step-finds-its-actor). |
| `forkFrom` | No | Start this step's actor as a copy of the actor of that key. See [Forks](#forks). |
| `image` | When the step has neither `key` nor `forkFrom` | The image to create the actor from, pinned by digest. |
| `resources` | No | The actor's CPU and memory, only with `image`. See [Size](#size). |
| `command` | Yes | The command to run. The image's entry point is not used. |
| `args`, `workingDir` | No | As for a container. |
| `source` | No | A script, as for a `script` template: saved to a file whose path is the command's last argument. |
| `env` | No | Variables, each with a `name` and a literal `value`. |

`image` takes the forms `name@sha256:<digest>` and `name:tag@sha256:<digest>`.
You can't set it with `forkFrom`, because a fork copies its source's image.
`env` has no `valueFrom`, because no credential enters the actor.

### How a step finds its actor

Keys belong to one workflow: two workflows that use the key `session` have an actor each.

| Step has | Actor of the key exists | Result |
|---|---|---|
| `key`, `image` | No | Creates the actor from `image`. |
| `key`, `image` | Yes | Reuses it. `image` must be the actor's image, or the step errors. |
| `key` | Yes | Reuses it. |
| `key` | No step has created it | The step errors. |
| `key` | It ran a step and is now gone | The step errors: the workflow does not create it again. |
| `key`, `forkFrom` | No | Creates a copy of the actor of `forkFrom` as the actor of `key`. |
| `forkFrom` | - | Creates a one-off copy, deleted when the step ends. |
| `image` | - | Creates a one-off actor, deleted when the step ends. |

A workflow uses at most 100 keys.
A step that would create the actor of one more key errors, with a message that says so.

A step that errors ends in the `Error` phase, not `Failed`: `depends: step.Failed` does not match it, and neither does a `retryStrategy` with the default `retryPolicy`, `OnFailure`.

### Forks

A fork copies its source as it was when it was last suspended, and what the copy does never changes the source.
The step stays `Pending` while its source runs a step, and starts once the source is suspended.
The step must come after the step that last used its source, by `depends` or by steps order, or it fails with a message that says so.
The step errors if no step has created its source.

### Size

`resources.limits` sets the CPU and memory of the actor that the step creates from `image`.
An actor whose template sets neither gets 1 CPU and 1Gi of memory.
There are no `requests`, and only `cpu` and `memory` are allowed, each more than 0, and at most the largest size your administrator allows in `actors.limits.max`.
A step that reuses an actor runs at the size the actor was created with, and a fork at its source's size.

An actor's size is a reservation, not a request or limit in the pod sense.
Its whole size is reserved on its Agent Substrate worker while it runs, whether or not the step uses it, and a suspended actor holds none.
The size also caps the actor: on gVisor it covers the whole sandbox, including gVisor's own processes and the files in `/tmp`.
Allow about 64Mi of memory for the executor and gVisor, more if the step starts many processes: 250m CPU and 256Mi suit a small shell or Python step.
An actor that runs out of memory slows down and is then killed, usually within seconds, but it can also hang, so set a `timeout` on a step that may run out of memory.

## Ordering

The steps of one actor run one at a time.
So each actor step that uses a key, to reuse it, create it or fork from it, must run after the step that last used that key's actor:

* it has that step as an ancestor in the DAG or the steps, or
* it is a later attempt of the same retried step, or
* it is in the workflow's exit handler, and that step is not.

Forks of one key may run at the same time.

`argo lint` and the workflow controller refuse two actor steps of one steps or DAG template that use the same literal `key`, always run, and have no order between them.
In other cases, for example when the key holds a parameter, when a step has a `when`, or when the DAG has a `depends` such as `a.Failed`, the step that starts second fails and is not retried.
For this reason, a loop (`withItems`, `withParam`, `withSequence`) over steps that reuse one key fails: give each item its own key, fork from the key, or loop inside one step.

### Paths in a shared actor

Before an actor step runs, its actor's executor removes what an earlier step left at the step's declared output paths, `outputs.parameters[].valueFrom.path` and `outputs.artifacts[].path`, so a step never reports an earlier step's output as its own.
If an output path holds the step's `workingDir`, that directory is kept but emptied.
Steps on one key can therefore write their outputs to the same path, but a step must not declare as an output a file or directory that it needs to read: read it from another path, or pass it as an input.

An input artifact replaces what is at its path, a file or a whole directory, whether it came from the image or from an earlier step.
So give an input artifact a path of its own, not a directory whose other files the step needs.

The actor's executor keeps its own files in `/argo-tasks`, and the step errors if a path would replace or clear them:

* An output path must be absolute, and must not hold `/argo-tasks` or the executor's own files.
* An input artifact's path must be absolute, must not be `/`, must not be in or hold `/argo-tasks`, and must not hold the executor's own files or another input artifact.

## Actor lifetime

`spec.actorGC.strategy` says what happens to the workflow's keyed actors when it completes:

| Strategy | Keyed actors when the workflow completes |
|---|---|
| `OnWorkflowCompletion` (default) | Deleted. |
| `Retain` | Suspended and released. See [Released actors](#released-actors). |

```yaml
spec:
  actorGC:
    strategy: Retain
```

An actor without a key is deleted when its step ends, whatever the strategy.

The workflow controller adds the `workflows.argoproj.io/actors` finalizer to a workflow that runs actor steps, and removes it once it has deleted or released the workflow's actors.
So you can't delete such a workflow while Agent Substrate is unreachable: see [Actor cleanup](configure-actor-templates.md#actor-cleanup).

### Released actors

With `Retain`, a keyed actor is suspended when the workflow completes, and `status.actors` records it as `Released`.
Released is final: Argo never touches a released actor again.
No other workflow can use it, nothing deletes it, and `argo retry` refuses to retry the workflow.
An actor that had crashed can't be suspended: it is left as it is, and stays `Crashed`.

You can go on using a released actor through Agent Substrate, for example with `kubectl ate proxy`, which resumes it.
Delete it there once you are done with it, for example with `kubectl ate delete actor`.

### Actors in the workflow status

`status.actors` lists the actors the workflow is responsible for.
Each record holds the actor's `name` in Agent Substrate, its `key`, `state`, `image`, `resources`, `stepCount`, and `lastNodeID`, the node that last used it.

A workflow keeps one record per key.
A keyed actor's record stays after the actor is deleted, with state `Deleted`, so that a later step on the same key knows the key ran before.
A record of a one-off actor is dropped once its step ends, and the actor's name stays on the node, in `actorTask.actorName`.

## Retries

A retried actor step restarts from the state its actor had before the first attempt:

* A step with a `retryStrategy` that runs in an existing keyed actor checkpoints the actor before its first attempt.
  After each failed attempt, the workflow controller reverts the actor to that checkpoint, and leaves it reverted after the last one.
* A step that creates its key's actor has no checkpoint: the workflow controller deletes the actor after each failed attempt, and the next attempt creates it again.
  After the last failed attempt the key reads as never created: a later step on the key with `image` creates the actor again, and one without `image` fails.
* A step without `key` gets a new actor for each attempt.

`retryStrategy` decides whether and when there is another attempt, as for a pod.
An actor that dies while its step runs, for example out of memory, crashes: the node errors with `actor crashed:` and the reason.
Without an `expression`, the default `retryPolicy` is `OnFailure`, which does not retry an error, so set `retryPolicy: Always` or `OnError` to retry after a crash.

A step without a `retryStrategy` has no checkpoint.
A later step on the same key, through `depends: x.Failed`, `continueOn` or an exit handler, finds the actor as the failure left it.

### Retrying and resubmitting a workflow

`argo retry` and `argo resubmit --memoized` refuse what would run a step in an actor whose state is lost:

* `argo retry` refuses to run again a step with `key` or `forkFrom`, and so refuses a workflow whose exit handler ran one, since a retry runs the exit handler again.
* `argo retry` refuses a workflow that released an actor (`actorGC` `Retain`).
* `argo resubmit --memoized` refuses to run again a step with `key` or `forkFrom`, and to keep a step that used a key: the new workflow has none of the old one's actors.

In each case, `argo resubmit` without `--memoized` runs the whole workflow again, with new actors.

## Variables

These [variables](variables.md) have a value of their own in an actor template:

* `{{node.taskName}}` is the name of this attempt of the step: the name its pod would have had.
  It works in `command`, `args`, `workingDir`, `source`, `env` and artifact keys.
  The workflow controller reads the other fields before it sets this variable, so don't use it there: in `key`, for example, it stays as written.
* `{{pod.name}}` is not available, because an actor step has no pod: use `{{node.taskName}}`.
* `{{retries}}` is the number of the attempt, from 0, and `{{lastRetry.exitCode}}`, `{{lastRetry.status}}`, `{{lastRetry.duration}}` and `{{lastRetry.message}}` describe the attempt before, when the template has a `retryStrategy`.
* `{{inputs.artifacts.<name>.path}}`, `{{outputs.artifacts.<name>.path}}` and `{{outputs.parameters.<name>.path}}` are the paths in the actor.

## Fields

An actor step can use a template or workflow field as a pod step does, with an actor meaning of its own, or not at all, in which case `argo lint` and the workflow controller refuse it with a message that names it.

| Field | Actor step |
|---|---|
| `inputs.parameters`, `outputs.parameters` (`valueFrom.path`), `outputs.result`, `outputs.exitCode` | As for a pod. |
| `synchronization`, `pendingTimeout`, `metrics`, lifecycle hooks and exit handlers | As for a pod. |
| `inputs.artifacts`, `outputs.artifacts`, `archiveLocation`, `artifactGC` | S3 and raw input artifacts only. See [Artifacts](#artifacts). |
| `archiveLogs` | As for a pod, S3 only. See [Logs](#logs). |
| `timeout`, `activeDeadlineSeconds`, `spec.activeDeadlineSeconds`, `retryStrategy.backoff.maxDuration` | One deadline. See [Deadlines](#deadlines). |
| `retryStrategy` | As for a pod, from a checkpoint (see [Retries](#retries)), without `affinity`. |
| `argo stop`, `argo terminate`, and the `Stop` and `Terminate` [WorkflowActions](workflow-actions.md) | As for a pod. See [Stopping](#stopping). |
| `spec.parallelism`, and `parallelism` and `failFast` on steps and DAG templates | As for a pod. See [Parallelism](#parallelism). |
| `automountServiceAccountToken` | Only `false`: no token enters the actor. |
| `memoize`, `pool`, and `parallelism` and `failFast` on the actor template itself | Refused. |
| `daemon`, `sidecars`, `initContainers`, `volumes`, `podSpecPatch`, `nodeSelector`, `affinity`, `tolerations`, `securityContext`, `serviceAccountName`, `executor`, `metadata` and the other pod fields of the template | Refused: an actor has no pod. An empty value, such as `daemon: false` or `volumes: []`, is not refused. |
| `spec.templateDefaults.actor` | Refused: set actor fields on each template. In `workflowDefaults`, ignored: see [Configuring Actor Templates](configure-actor-templates.md#the-actors-configuration). |
| Pod fields of `spec.templateDefaults`, for example `nodeSelector` | Not applied to actor templates. |
| Pod fields of the workflow spec, for example `spec.nodeSelector` or `spec.podGC` | Apply to pod steps and to the workflow's argo-agent pod only. |

An actor step's `resourcesDuration` comes from its actor's size: see [Resource Duration](resource-duration.md#actor-steps).

`argo lint` runs the checks that need no configuration.
The checks against your administrator's configuration, such as the S3 endpoints and `actors.limits.max`, run in the workflow controller when the workflow starts, and fail the workflow.

### Deadlines

The workflow controller sends the earliest of the step's deadlines with the step: `spec.activeDeadlineSeconds`, `retryStrategy.backoff.maxDuration`, the template's `timeout` from when the node started, and the template's `activeDeadlineSeconds` from when the step is offered to its actor.
So time that the step spends `Pending` counts towards `timeout`, but not towards the template's `activeDeadlineSeconds`.
Exit handlers ignore `spec.activeDeadlineSeconds`.
At the deadline, the actor's executor stops the step's command with `SIGTERM`, and kills it 30 seconds later.

### Stopping

`argo stop` stops the running actor steps other than exit handlers, and `argo terminate` stops all of them.
The node fails at once, and the workflow completes once the step has reported its last outputs and log, or after 60 seconds.
The actor stays busy until its step has stopped, so a later step in the same actor, such as an exit handler, starts after that.

### Parallelism

`spec.parallelism` counts an actor step from when the workflow controller starts its actor, so it bounds the actors that run at once.
`parallelism` on a steps or DAG template counts an actor step while its node is `Pending` or `Running`, as it counts a pod step.

### Artifacts

Actor steps load and save S3 artifacts by pre-signed URL, so no credential enters the actor.
Raw input artifacts, whose data is in the workflow, need no store.
argo-agent signs the URLs when it hands the step to its actor, with the S3 access keys from the artifact repository's Secrets, or those of the artifact's own location.
`artifactGC` deletes an actor step's artifacts as it deletes a pod step's.

* `argo lint` refuses a literal artifact location of another kind than S3, including a raw output artifact, and the workflow controller refuses an artifact repository of another kind when the workflow starts.
* An actor reaches only the artifact repository's S3 endpoint, and the hosts your administrator lists in `actors.substrate.egress`: the workflow controller refuses an artifact with another endpoint.
* An S3 location needs an `endpoint`, as for pods.
  For AWS, set the regional endpoint of the bucket's region, `s3.<region>.amazonaws.com`, or a FIPS or PrivateLink endpoint: the global endpoint `s3.amazonaws.com` and other hosts that the URL would be signed for in their place are refused.
* An in-cluster store needs its full name in `endpoint`, for example `minio.argo.svc.cluster.local:9000`, not `minio:9000`: actors resolve names through Agent Substrate, not through the namespace's DNS search path.

The workflow controller errors the step before it starts if the artifact repository, or an artifact's S3 location, has a `sessionTokenSecret`, because a URL signed with a session token expires with the token.

argo-agent errors the node when it hands the step out if the S3 location has settings that a pre-signed URL can't honour:

* credentials other than access keys from a Secret: IRSA, workload identity, `useSDKCreds` and `roleARN`, because URLs signed with temporary credentials can expire before the step ends;
* `createBucketIfNotPresent`, because a URL can't create a bucket;
* `caSecret`, because the actor verifies the endpoint against its own certificate authorities;
* `encryptionOptions`, because they need request headers that a URL does not carry;
* `archive: none` on an output artifact, because a URL carries one object.

Each URL is valid for `actors.signedURLLifetimeSeconds`, 6 hours unless your administrator sets it, or until shortly after the step's deadline when that comes sooner.
So a step that runs for longer than `actors.signedURLLifetimeSeconds` can't save its output artifacts or its log.

Only the outputs the template declares are kept.
A step whose result is too large for a Kubernetes object, for example because of a large output parameter or `outputs.result`, errors, or stays `Failed` if its command failed: save large outputs as artifacts.

## Logs

Actor steps have no live logs: `argo logs` shows nothing for them.
Their logs can be [archived](configure-archive-logs.md) as a pod's are: `archiveLogs` on the template, in `spec` or in the artifact repository decides, with the same precedence as for pods.
The actor's executor saves the step's stdout and stderr, combined, as the node's `main-logs` artifact, once the step ends, also when it fails or reaches its deadline.
Log archiving needs an S3 artifact repository, as artifacts do.
Fetch an archived log with `argo cp`, for example `argo cp my-wf . --node-id my-wf-1234 --artifact-name main-logs`.

Agent Substrate copies each actor's output into the log of the worker pod that runs it, where your cluster's log pipeline may collect it.
Argo does not redact that output, so don't print secrets in actor steps.

## Network access

An actor reaches only:

* the workflow's argo-agent, from which it pulls its steps;
* the S3 endpoint of the workflow's artifact repository;
* the hosts your administrator lists in `actors.substrate.egress`, over HTTPS on port 443.

An actor's network access is fixed when it first runs: a later step can't add a host or an artifact store.

Your administrator can give a host in `actors.substrate.egress` a [credential](configure-actor-templates.md#egress-credentials), such as an API key.
The egress gateway then replaces a header of your requests to that host with the credential, only if the request carries that header.
So send a placeholder, for example `Authorization: placeholder`: the step uses the key without holding it.

Agent Substrate's egress gateway intercepts the TLS connections to the hosts in `actors.substrate.egress`.
When there is at least one such host, `SSL_CERT_FILE` in the actor points at a bundle with the gateway's certificate authority and the public ones, which Go, Python's standard library and OpenSSL read.
Programs that don't read it need their own setting, for example `GIT_SSL_CAINFO="$SSL_CERT_FILE"` for git, `REQUESTS_CA_BUNDLE="$SSL_CERT_FILE"` for Python's `requests`, or `NODE_EXTRA_CA_CERTS="$SSL_CERT_FILE"` for Node.js.

## Examples

Plan, approve and implement in one actor, as in [`actor-plan-approve-implement.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-plan-approve-implement.yaml) without its parameter.
It needs `github.com`, `proxy.golang.org` and `sum.golang.org` in `actors.substrate.egress`:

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
      resources:
        limits:
          cpu: "1"
          memory: 1Gi
      command: [sh]
      source: |
        set -e
        # git does not read SSL_CERT_FILE, which holds the egress gateway's CA.
        export GIT_SSL_CAINFO="$SSL_CERT_FILE"
        git -c advice.detachedHead=false clone --depth 1 --branch v1.9.3 https://github.com/sirupsen/logrus /work/src
        cd /work/src
        go get github.com/stretchr/testify@v1.9.0
        go mod tidy
        git diff > /tmp/plan.diff
    outputs:
      parameters:
      - name: diff
        valueFrom:
          path: /tmp/plan.diff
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
        git -c user.name=argo -c user.email=argo@example.com commit -q -am "upgrade testify"
        git show --stat
```

The actor is suspended while the workflow waits at `approve`, and resumed for `implement`, which finds the uncommitted change and the module cache that `plan` left.
Read the diff in the `diff` output parameter of `plan`, for example in the UI, then resume the workflow with `argo resume`.

The other examples:

* [`actor-warm-ci.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-warm-ci.yaml) builds a Go repository once, then tests its packages in parallel forks of the warm actor.
* [`actor-retry-from-checkpoint.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-retry-from-checkpoint.yaml) fails a first attempt after it has changed the actor's files, and the retry finds them reverted.
* [`actor-egress.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-egress.yaml) runs code in a one-off actor that can reach only a host that `actors.substrate.egress` lists.

Each example lists at its top the hosts that it needs in `actors.substrate.egress`.

## Limitations

These are not supported:

* Artifacts and archived logs in stores other than S3, and the S3 settings listed in [Artifacts](#artifacts).
* Credentials in the actor: `env` takes literal values only.
  Your administrator can have the egress gateway [add a credential](#network-access) to requests instead.
* Live logs.
* Choosing, per workflow or per template, the Agent Substrate workers an actor runs on: one worker selector applies to every actor.
* Re-running a step with `key` or `forkFrom` with `argo retry` or `argo resubmit --memoized`: use `argo resubmit`.
* More than 100 keys in a workflow.
* `memoize` on an actor template.

Other things to know:

* A suspended actor holds no CPU or memory, but the workflow's argo-agent pod runs until the workflow completes and its actors are deleted or released.
* An actor step takes longer than its command.
  The workflow controller starts or resumes the actor first, and looks at the step again one second after each call to Agent Substrate returns, or after `DEFAULT_REQUEUE_TIME` if the call failed.
  After the step ends, the workflow moves on at its next reconciliation, up to `DEFAULT_REQUEUE_TIME` later unless your administrator sets [`COMPLETED_REQUEUE_TIME_MS`](configure-actor-templates.md#how-the-workflow-controller-calls-agent-substrate).
  The first actor of an image takes longer still, while Agent Substrate takes the image's first snapshot.
* The WorkflowTaskSet holds the template of each actor step in flight, and is not offloaded: bound a wide fan-out of actor steps with `parallelism` (see [WorkflowTaskSet Size Limit](http-template.md#workflowtaskset-size-limit)).
* When an actor or its executor crashes, the step's log is not archived: its output is only in the log of the Agent Substrate worker pod.
* If an HTTP or plugin step runs first, and the workflow reaches actor templates only through a `templateRef` in a hook, or through a `templateRef` that contains a variable such as `{{item}}`, the first actor step waits until no HTTP or plugin step runs, and then replaces the argo-agent pod with one that serves actors.
  If such an HTTP or plugin step waits for that actor step, neither finishes.
* A step that reports after the 60 seconds that `argo stop`, `argo terminate` or its deadline leave it loses its outputs: the files it saved to the artifact repository are not recorded on the node, and `artifactGC` does not delete them.
* If argo-agent restarts while a step runs and the executor can't report the step's result, the node fails 60 seconds after its deadline, or, with no deadline, waits until you run `argo stop` or `argo terminate`.
* A released actor created by a fork keeps the Agent Substrate tag it was forked from: delete the tag after you delete the actor.
* An output artifact is at most 5GB, as an actor saves each with one pre-signed S3 `PUT`.
* An S3 host listed in `actors.substrate.egress` is reached only over HTTPS on port 443.
* The workflow controller sets no OpenTelemetry exporter in an actor, so the executor's [traces](tracing.md#run_actor_task) of an actor step are exported only if the step sets `OTEL_EXPORTER_OTLP_ENDPOINT`.
