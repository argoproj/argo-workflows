# Workflow Actions

> v4.2 and after

A WorkflowAction requests an action on a Workflow: `Suspend`, `Resume`, `Stop`, `Terminate`, `Set` or `Retry`.
Instead of clients modifying the Workflow directly, the workflow controller performs the action inside its reconciliation loop and reports the outcome on the WorkflowAction's `status`.
This makes actions serialized with reconciliation, observable when they fail, and available to `kubectl`-only users without the Argo Server.

The Argo Server's stop, terminate, suspend, resume, set and retry endpoints, the `argo stop`, `argo terminate`, `argo suspend`, `argo resume`, `argo node set`, `argo retry` and `argo archive retry` commands, and the UI's buttons for them all use WorkflowActions automatically.
You only need to create WorkflowActions yourself when working directly against the Kubernetes API.

## Example

```yaml
apiVersion: argoproj.io/v1alpha1
kind: WorkflowAction
metadata:
  generateName: my-wf-resume-
spec:
  workflowRef:
    name: my-wf
  action: Resume
  resume:
    nodeFieldSelector: displayName=approve
    outputParameters:
      approved: "true"
```

The `outputParameters` in this example only work if the suspend template of the `approve` node declares `approved` as an output parameter with `valueFrom.supplied`, as [`suspend-template-outputs.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/suspend-template-outputs.yaml) does.
Otherwise the action fails with `InvalidAction`.

`workflowRef` also takes an optional `uid`: set it to the target Workflow's `metadata.uid`, and if that Workflow has been deleted and recreated under the same name, the action fails with `WorkflowNotFound` instead of acting on the new one.

Create it in the same namespace as the target Workflow:

```bash
kubectl create -f action.yaml
kubectl get wfa
kubectl describe wfa my-wf-resume-abcde  # the outcome is also recorded as an Event on the action
```

`outputParameters` requires a `nodeFieldSelector`: the API rejects an action that sets `outputParameters` without one.
A `nodeFieldSelector` on its own is valid, and is what `argo resume --node-field-selector` sends.
[Resume](#resume) describes the other `resume` parameters.
If the controller is configured with an [instance ID](scaling.md#declarative-usage), the action must carry the `workflows.argoproj.io/controller-instanceid` label, like every other resource that controller watches; without it the action is never processed and stays `Pending`.

The `resume` parameter block is only valid with `action: Resume`, `stop` only with `action: Stop`, `set` only with `action: Set`, and `retry` only with `action: Retry`:

```yaml
spec:
  workflowRef:
    name: my-wf
  action: Stop
  stop:
    message: stopped by the release manager
    nodeFieldSelector: displayName=approve  # optional: fail matching suspended nodes instead of stopping the whole workflow
```

A Set changes the active suspend nodes that match its `nodeFieldSelector`, as `argo node set` does, and requires a `set` parameter block:

```yaml
spec:
  workflowRef:
    name: my-wf
  action: Set
  set:
    nodeFieldSelector: displayName=approve     # required
    phase: Succeeded                           # optional: Succeeded, Failed or Error
    message: approved by the release manager   # optional
    outputParameters:                          # optional
      approved: "true"
```

It must set at least one of `phase`, `message` and `outputParameters`, and records `message` on the nodes as given.
As in the Resume example, `outputParameters` only work for parameters the node's suspend template declares with `valueFrom.supplied`, and each can be set only once.
Without a `phase` the nodes stay suspended, so a Set can fill in output parameters ahead of a later Resume.
A Resume with `allNodes` appends its own message to one a Set left on a node; a Resume with a `nodeFieldSelector` replaces it.

`Suspend` and `Terminate` take no parameters.
The spec is immutable after creation.

## Resume

A Workflow can be held by its own suspension, which comes from a Suspend action, `spec.startSuspended` or `spec.suspend`, and by suspend nodes that are waiting.
A Resume names which of them it resumes, in its `resume` parameter block:

| Field | Resumes |
|---|---|
| `workflow: true` | The Workflow's own suspension. On its own it leaves suspend nodes waiting. |
| `nodeFieldSelector` | The waiting suspend nodes that match it. On its own it leaves the Workflow's own suspension in place. |
| `allNodes: even-ones-i-have-not-seen` | Every suspend node that is waiting when the controller applies the action. On its own it leaves the Workflow's own suspension in place. |

Set `workflow` together with `nodeFieldSelector` or `allNodes` to resume both in one action:

```yaml
spec:
  workflowRef:
    name: my-wf
  action: Resume
  resume:
    workflow: true
    nodeFieldSelector: id=my-wf-1234567890
```

The action either applies completely or fails and leaves the Workflow unchanged.
You can't combine `allNodes` with `nodeFieldSelector`.

A Resume that sets none of the three resumes the Workflow's own suspension, but only if no suspend node is waiting.
If one is waiting, the action fails with `InvalidAction` and changes nothing, and its `message` lists the waiting nodes with the `id=` selector of each.
A Resume therefore only completes the suspend nodes it names.
Otherwise a Resume that is sent twice, or sent from a page that is out of date, completes a suspend node that started waiting after its requester last looked.
`allNodes` does complete such nodes, so its only valid value says so; use `nodeFieldSelector: id=<node ID>` unless you want that.

`argo resume` sets `workflow` with `--workflow`, `nodeFieldSelector` with `--node-field-selector` and `allNodes` with `--all-nodes`.
When it fails because suspend nodes are waiting, it prints the command that resumes each of them.

## Retry

A Retry runs the failed nodes of a completed Workflow again, as `argo retry` does.
It is the only action that can be applied to a completed Workflow, and fails with `InvalidAction` on one that isn't.

```yaml
apiVersion: argoproj.io/v1alpha1
kind: WorkflowAction
metadata:
  generateName: my-wf-retry-
spec:
  workflowRef:
    name: my-wf
  action: Retry
  retry:                                # optional, as is each of its fields
    parameters:                         # override the Workflow's arguments
      environment: staging
    restartSuccessful: true             # also run these successful nodes again
    nodeFieldSelector: displayName=build
```

Set `restartSuccessful` and `nodeFieldSelector` together or not at all; both are needed to retry a Workflow that succeeded.
Only nodes that run again see the new `parameters`.

The controller first deletes the pods of the nodes it runs again, and retries the Workflow once they are gone.
Until then the action stays `Pending`, with a `WorkflowActionWaiting` Event that names one of the pods, which `kubectl describe wfa` shows.
This usually takes a few seconds, but longer if there are many pods.
A pod that can't finish terminating, for example because its node is down, holds the retry up until you force-delete the pod.
`argo retry`, `argo archive retry` and the UI report `DeadlineExceeded` after 30 seconds, but the controller still retries the Workflow when the pods are gone.
To give up on a waiting Retry, delete the WorkflowAction; deleting the Workflow also ends it.
The controller doesn't delete a Workflow whose [TTL](fields.md#ttlstrategy) expires while a Retry of it is pending.

Actions created after a Retry wait for it and then apply to the retried Workflow, so you can create a Retry and then a Suspend.
If the Retry fails, so do they, unless they are Retries themselves.

To retry a Workflow that is only in the [workflow archive](workflow-archive.md), set `archived`, and the archived Workflow's name and UID:

```yaml
spec:
  workflowRef:
    name: my-wf
    uid: 0c8f5d0e-2f0b-4f4e-8f0f-6f3f4f1c9b7d  # as `argo archive list` shows
  action: Retry
  retry:
    archived: true
```

The controller recreates the Workflow under its old name with a new UID, which the action's status reports:

```yaml
status:
  phase: Succeeded
  resultingWorkflow:
    name: my-wf
    uid: 3a0b5a3e-5c0e-4b5e-9a54-0d6d3c1f7f0a
```

The action must be in the namespace the Workflow was archived from, and fails with `WorkflowNotFound` if another Workflow has taken the name.
If the archived Workflow itself is still in the cluster, the action fails with `InvalidAction`: retry it without `archived`.
While the archive's database is unavailable, the action stays `Pending`.

## Outcome

The controller records the outcome on the action's status:

```yaml
status:
  phase: Succeeded
  completionTime: "2026-09-09T12:00:00Z"
```

| Phase | Reason | Meaning |
|---|---|---|
| `Pending` (or empty) | | The controller has not yet processed the action, or it is a [Retry](#retry) that is waiting, for example for pods to be deleted. |
| `Succeeded` | | The action was applied, or the Workflow was already in the requested state, for example a Suspend of a suspended Workflow. |
| `Failed` | `WorkflowNotFound` | The target Workflow does not exist, or exists with a different `uid` than the one in `workflowRef`. For a Retry with `archived`, it isn't in the archive either. The action is not attempted again. |
| `Failed` | `WorkflowCompleted` | The target Workflow already completed, and the action isn't a Retry. |
| `Failed` | `InvalidAction` | The action could not be applied, for example a `nodeFieldSelector` matching no suspended nodes, as when repeating a Stop, Resume or Set whose nodes an earlier action already completed, a [Resume](#resume) that names nothing while a suspend node is waiting, a Set of an output parameter that is already set, or a Retry of a Workflow that isn't completed; `message` has the details. |
| `Failed` | `InternalError` | The action was valid, but the controller could not carry it out, for example because a resource quota prevented a change, or the retried Workflow would be too large to store; `message` has the details. |

You can repeat a Suspend, a Terminate, a Stop without a `nodeFieldSelector`, or a Resume that names only the Workflow's own suspension: it succeeds when the Workflow is already in the requested state.
Repeating a Resume with `allNodes` completes the suspend nodes that started waiting since the first one.
A Set that only sets a `message` can be repeated while the nodes are suspended.

A Terminate, or a Stop without a `nodeFieldSelector`, is recorded in the Workflow's `status.shutdown`, which supersedes `spec.shutdown`.
A Stop with a `nodeFieldSelector` only fails the matching suspended nodes.
The Workflow's `status.suspended` records the suspension state accepted by the controller, mirrored with the deprecated `spec.suspend` so older clients can still suspend and resume.
A Resume of the Workflow's own suspension clears both; a Resume that names only suspend nodes completes them and leaves both unchanged, as a Set does.
So on a suspended Workflow, a node completed by a Set, or by a Resume that doesn't set `workflow`, does not let the Workflow continue until a Resume of the Workflow's own suspension.
The requester's identity labels on the action (set by the Argo Server) are copied to the Workflow when the action is applied, replacing those of any earlier action, as is the `workflows.argoproj.io/action` label (for example `Set` after `argo node set`).
Anyone who can create a WorkflowAction can set these labels themselves, so for an action created directly with `kubectl` they are only a claim; the Kubernetes audit log records who created it.
When an action is applied, the controller emits an Event on both the action and the Workflow.
When an action fails, for example with `InvalidAction`, the only Event is on the action.
Pending actions are applied in `creationTimestamp` order; actions created within the same second are applied in the order the Kubernetes API server stored them.

## Garbage collection

The controller deletes actions after they reach a terminal phase, once the TTL configured by `workflowActionTTLSeconds` in the [workflow controller ConfigMap](workflow-controller-configmap.md) expires.
The default is 86400 (24 hours).
Until then anyone who can read `workflowactions` in the namespace can see what an action asked for, including its message and output parameters, even if it failed.

## RBAC

Creating an action with `kubectl` needs only `create` on `workflowactions`.
The Argo Server creates the action, and then `get`s and `watch`es it to report its outcome, with the identity it uses for the request, so that identity needs `create`, `get` and `watch` on `workflowactions`.
Which identity that is depends on the [auth mode](argo-server-auth-mode.md): the caller in `client` mode, and the Argo Server's service account in `server` mode.
In `sso` and `header` modes it is the Argo Server's service account or, with [SSO RBAC](argo-server-sso.md#sso-rbac) or [header RBAC](argo-server-header-auth.md#rbac), the service account the caller maps to.
The `argo` CLI without an Argo Server creates and watches the action with the credentials it runs with, so they need `create`, `get` and `watch` on `workflowactions` too.
That includes a workflow step that runs `argo stop`, `argo terminate`, `argo suspend`, `argo resume`, `argo node set` or `argo retry` under its pod's service account.
None of these need the `patch` or `update` on `workflows` that the old mechanism required, nor does a retry need `delete` on `pods`.
`argo archive retry` also needs `get` on `workflows`, as reading the archive does, but no longer `create`.
The bundled aggregate cluster roles grant `workflowactions` access alongside the other Argo resources; hand-written roles must be extended when upgrading to v4.2.

To allow some actions but not others, use a [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/) — no webhook or policy engine required.
A Set can complete a suspended node, as a Resume or Stop with a `nodeFieldSelector` does, and supply its output parameters, so a policy that restricts `Resume` or `Stop`, for example to control who approves a suspend step, must restrict `Set` too.
A Resume can supply output parameters as well, so a policy that controls who supplies them must restrict both `Set` and a Resume that has them, which the expression `object.spec.action != 'Resume' || !has(object.spec.resume) || !has(object.spec.resume.outputParameters)` rejects.
A Retry can change the Workflow's parameters, and can recreate an archived Workflow in the action's namespace for anyone who knows its UID, without `create` or `update` on `workflows`.
If that matters, restrict `Retry`, or only retries that do one of these, with one of these expressions in the policy below:

* No changed parameters: `!has(object.spec.retry) || !has(object.spec.retry.parameters)`
* No archived Workflows: `!has(object.spec.retry) || !has(object.spec.retry.archived) || !object.spec.retry.archived`

The policy sees the identity that creates the action.
That is the user for `kubectl`, for the `argo` CLI without an Argo Server, and for the Argo Server in `client` auth mode, where this example applies.
In the other auth modes it is a service account, as described above, so the user's groups never match: match the service account in `request.userInfo.username` instead.

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: deny-terminate-for-devs
spec:
  matchConstraints:
    resourceRules:
      - apiGroups: ["argoproj.io"]
        apiVersions: ["v1alpha1"]
        operations: ["CREATE"]
        resources: ["workflowactions"]
  validations:
    - expression: >-
        object.spec.action != 'Terminate' ||
        !('developers' in request.userInfo.groups)
      message: developers may not terminate workflows
---
# a policy does nothing until a binding enforces it
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: deny-terminate-for-devs
spec:
  policyName: deny-terminate-for-devs
  validationActions: [Deny]
```

## Compatibility

Directly setting `spec.shutdown` or `spec.suspend` on a running Workflow still works and is deprecated; the [`deprecated_feature`](metrics.md#deprecated_feature) metric counts remaining uses.
`spec.shutdown` has no effect once a Terminate, or a Stop without a `nodeFieldSelector`, has set `status.shutdown`.
To create a Workflow suspended, set `spec.startSuspended: true`.
Setting `spec.suspend` at creation time still works and is not deprecated.
`spec.startSuspended` is honored once, before anything has run: retrying the Workflow sets it to `false`, so the retry does not suspend again.
An Argo Server v4.2 or later requires a workflow controller v4.2 or later to perform actions; against an older controller the action endpoints time out after 30 seconds.
This applies to the `argo` CLI without an Argo Server too (the Kubernetes API mode): it creates a WorkflowAction and waits for the controller, so the controller must be running, and the WorkflowAction CRD installed, for `argo stop`, `argo terminate`, `argo suspend`, `argo resume`, `argo node set` and `argo retry` to work.
When the endpoints do time out, the action stays recorded and the controller may still apply it.
It can also still fail, for example with `WorkflowCompleted` if the Workflow completes first, so check its [outcome](#outcome) with `kubectl get wfa`.
An older controller never processes the action: it stays `Pending` until you delete it.
