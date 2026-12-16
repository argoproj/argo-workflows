## Addendum: `argo node set` as a `Set` action

The proposal missed one server-side workflow writer: `argo node set`, which calls `SetWorkflow` (`PUT /api/v1/workflows/{namespace}/{name}/set`). With commit 1 (#16920) merged, `SetWorkflow` and retry are the only server endpoints that still read, modify and write back `status.nodes` (`updateSuspendedNode` in `workflow/util`). #16920 documented this gap in `docs/workflow-actions.md` and `docs/upgrading.md`.

The UI uses it too. The suspend-node "Resume" popup sends two requests: `set` to fill in the output parameters, then `resume`. These are not atomic, and the first one writes to the Workflow directly while the second creates an action.

### Proposed addition

Add `Set` to the `action` enum, along with a matching parameter block:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: WorkflowAction
metadata:
  generateName: my-wf-set-
spec:
  workflowRef:
    name: my-wf
  action: Set
  set:
    nodeFieldSelector: displayName=approve   # required
    phase: ""            # optional: Succeeded | Failed | Error
    message: ""          # optional
    outputParameters: {} # optional: supplied (valueFrom.supplied) outputs
```

- CEL: `set` requires `action: Set`, the same as `resume` and `stop`. `nodeFieldSelector` must be non-empty, and at least one of `phase`, `message` or `outputParameters` must be given.
- Semantics are the same as `node set` today. The action applies only to active suspend nodes that match the selector, which is the existing `ApplySuspendedNodeSetOperation` that the controller already uses for Resume/Stop with a selector. No matching suspend node, or an output parameter the node does not expect, fails the action. `SetWorkflow` maps that failure to `InvalidArgument`; today it returns `Internal`.
- The `SetWorkflow` API and `argo node set` CLI keep their signatures and follow the same sync contract as the other actions.

### Why a separate action, rather than folding into Resume/Stop

`node set` can do three things that Resume and Stop cannot:

- set phase `Error`
- set a message or outputs while leaving the node suspended (no phase)
- set a custom message together with `Succeeded` and outputs

Mapping `--phase Succeeded` to Resume and `--phase Failed` to Stop would mean rejecting the other forms, which breaks existing CLI usage for no gain. The enum was left open for cases like this one.

### UI follow-on

Add `outputParameters` to `WorkflowResumeRequest`, because the CRD's `resume.outputParameters` already exists but the API does not expose it. The suspend-node popup can then send one Resume action in place of set-then-resume.

### Effect on RBAC

Once `Set` and Retry (commit 2) have both landed, the server no longer updates Workflows for any action. Its remaining Workflow writes are create and the finalizer patch on delete. `argo node set` and the UI then need only `create`/`get`/`watch` on `workflowactions`, and no longer `update` on `workflows`.

### Commit plan

`Set` ships as its own PR in 4.2, independent of Retry.
