# Workflow RBAC

All pods in a workflow run with the service account specified in `workflow.spec.serviceAccountName`, or if omitted,
the `default` service account of the workflow's namespace. The amount of access which a workflow needs is dependent on
what the workflow needs to do. For example, if your workflow needs to deploy a resource, then the workflow's service
account will require 'create' privileges on that resource.

**Warning**: We do not recommend using the `default` service account in production. It is a shared account so may have
permissions added to it you do not want. Instead, create a service account only for your workflow.

The minimum for the executor to function:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: executor
rules:
  - apiGroups:
      - argoproj.io
    resources:
      - workflowtaskresults
    verbs:
      - create
      - patch
```

Templates that run on [hot workers](hot-workers.md) need more: see [the worker's service account](hot-workers.md#the-workers-service-account).

## Resource Templates

A [resource template](resource-template.md) needs the verbs that `kubectl` uses for its `action`, and `get`, on each resource it names.

A resource template with `mode: agent` also needs these on each resource it names:

| Verb | Use |
|---|---|
| `list`, `watch` | The agent watches the resource for `successCondition` and `failureCondition`. |
| `patch` | The agent labels the resource so that its watch finds it. |

Without `list` and `watch`, the node errors after 30 seconds.
Without `patch`, the node errors immediately.

It also needs the [agent role](https://github.com/argoproj/argo-workflows/tree/main/manifests/quick-start/base/agent-role.yaml).
