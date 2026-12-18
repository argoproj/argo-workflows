# Workflow Actions

> v4.2 and after

A WorkflowAction requests an action on a Workflow: `Suspend`, `Resume`, `Stop`, `Terminate` or `Set`.
Instead of clients modifying the Workflow directly, the workflow controller performs the action inside its reconciliation loop and reports the outcome on the WorkflowAction's `status`.
This makes actions serialized with reconciliation, observable when they fail, and available to `kubectl`-only users without the Argo Server.

The Argo Server's stop, terminate, suspend, resume and set endpoints, the `argo stop`, `argo terminate`, `argo suspend`, `argo resume` and `argo node set` commands, and the UI's buttons for them all use WorkflowActions automatically.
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
If the controller is configured with an [instance ID](scaling.md#declarative-usage), the action must carry the `workflows.argoproj.io/controller-instanceid` label, like every other resource that controller watches; without it the action is never processed and stays `Pending`.

The `resume` parameter block is only valid with `action: Resume`, `stop` only with `action: Stop`, and `set` only with `action: Set`:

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
A Resume without a `nodeFieldSelector` appends its own message to one a Set left on a node; a Resume with one replaces it.

`Suspend` and `Terminate` take no parameters.
The spec is immutable after creation.

## Outcome

The controller records the outcome on the action's status:

```yaml
status:
  phase: Succeeded
  completionTime: "2026-09-09T12:00:00Z"
```

| Phase | Reason | Meaning |
|---|---|---|
| `Pending` (or empty) | | The controller has not yet processed the action. |
| `Succeeded` | | The action was applied, or the Workflow was already in the requested state, for example a Suspend of a suspended Workflow. |
| `Failed` | `WorkflowNotFound` | The target Workflow does not exist, or exists with a different `uid` than the one in `workflowRef`. The action is not retried. |
| `Failed` | `WorkflowCompleted` | The target Workflow already completed. |
| `Failed` | `InvalidAction` | The action could not be applied, for example a `nodeFieldSelector` matching no suspended nodes, as when repeating a Stop, Resume or Set whose nodes an earlier action already completed, or a Set of an output parameter that is already set; `message` has the details. |

You can repeat a Suspend, a Terminate, or a Stop or Resume without a `nodeFieldSelector`: it succeeds when the Workflow is already in the requested state.
A Set that only sets a `message` can be repeated while the nodes are suspended.

A Terminate, or a Stop without a `nodeFieldSelector`, is recorded in the Workflow's `status.shutdown`, which supersedes `spec.shutdown`.
A Stop with a `nodeFieldSelector` only fails the matching suspended nodes.
The Workflow's `status.suspended` records the suspension state accepted by the controller, mirrored with the deprecated `spec.suspend` so older clients can still suspend and resume.
A Resume without a `nodeFieldSelector` clears both; with one, it completes only the matching suspend nodes and leaves both unchanged, as a Set does.
So on a suspended Workflow, a node completed by a Set or a Resume with a `nodeFieldSelector` does not let the Workflow continue until a Resume without one.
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
That includes a workflow step that runs `argo stop`, `argo terminate`, `argo suspend`, `argo resume` or `argo node set` under its pod's service account.
None of these need the `patch` or `update` on `workflows` that the old mechanism required.
The bundled aggregate cluster roles grant `workflowactions` access alongside the other Argo resources; hand-written roles must be extended when upgrading to v4.2.

To allow some actions but not others, use a [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/) — no webhook or policy engine required.
A Set can complete a suspended node, as a Resume or Stop with a `nodeFieldSelector` does, and supply its output parameters, so a policy that restricts `Resume` or `Stop`, for example to control who approves a suspend step, must restrict `Set` too.
A Resume can supply output parameters as well, so a policy that controls who supplies them must restrict both `Set` and a Resume that has them, which the expression `object.spec.action != 'Resume' || !has(object.spec.resume) || !has(object.spec.resume.outputParameters)` rejects.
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
This applies to the `argo` CLI without an Argo Server too (the Kubernetes API mode): it creates a WorkflowAction and waits for the controller, so the controller must be running, and the WorkflowAction CRD installed, for `argo stop`, `argo terminate`, `argo suspend`, `argo resume` and `argo node set` to work.
When the endpoints do time out, the action stays recorded and the controller may still apply it.
It can also still fail, for example with `WorkflowCompleted` if the Workflow completes first, so check its [outcome](#outcome) with `kubectl get wfa`.
An older controller never processes the action: it stays `Pending` until you delete it.
