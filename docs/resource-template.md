# Resource Template

See [Kubernetes Resources](walk-through/kubernetes-resources.md).

## Mode

`resource.mode` sets where a resource template runs.

| Value | Where |
|---|---|
| `pod` (default) | Each node runs in its own pod. |
| `agent` | All the Workflow's resource nodes run in one agent pod. |

`mode: agent` needs more [RBAC](workflow-rbac.md#resource-templates).

With `mode: agent`:

- The agent pod uses the Workflow's service account. Validation rejects a template that sets `serviceAccountName` or `executor.serviceAccountName`.
- `manifestFrom` errors the node.
- The `{{pod.name}}` variable is not available.
- The node's type is `ResourceAgent`, not `Pod`.
