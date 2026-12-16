Description: WorkflowAction CRD: stop, terminate, suspend, resume, node set and retry are performed by the workflow controller
Authors: [Alan Clucas](https://github.com/Joibel)
Component: General
Issues: 16741 2942 12538

Actions on a Workflow can be requested by creating a WorkflowAction resource, with `kubectl` or through the Argo Server.
The workflow controller performs the action inside its reconciliation loop and reports the outcome on the WorkflowAction's `status`, so a lost or invalid request is visible instead of silently ignored.
The Argo Server's stop, terminate, suspend, resume, set and retry endpoints now create WorkflowActions and wait up to 30 seconds for the controller to act, preserving their existing request and response shapes.
Stop and terminate intent accepted by the controller is recorded in the Workflow's `status.shutdown`, which supersedes `spec.shutdown`.
A new `spec.startSuspended` field is the preferred way to create a Workflow in the suspended state; it is honored exactly once, before anything has run, and retrying the Workflow turns it off.
Setting `spec.suspend` when creating a Workflow still works and is not deprecated.
Setting `spec.shutdown` or `spec.suspend` on a running Workflow still works in v4.2, is deprecated for removal in a later release, and is counted by the `deprecated_feature` metric.
An Argo Server v4.2 or later requires a workflow controller v4.2 or later to perform these actions; against an older controller the endpoints time out.
Completed WorkflowActions are deleted by the controller after a configurable TTL (`workflowActionTTLSeconds`, default 86400, 24 hours).
A Set action sets the phase, message or supplied output parameters of a Workflow's suspend nodes, as `argo node set` does; `argo node set` therefore no longer needs `update` on `workflows`.
Resuming a suspended node with output parameters from the UI is now a single Resume action, and the resume endpoint accepts `outputParameters` alongside `nodeFieldSelector`.
A Retry action retries a live Workflow, or one that is only in the archive, so the Argo Server no longer needs `delete` on `pods` or `update` on `workflows`, and `kubectl` users can retry.
