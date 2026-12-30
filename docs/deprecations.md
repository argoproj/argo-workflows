# Deprecations

Sometimes a feature of Argo Workflows is deprecated.
You should stop using a deprecated feature as it may be removed in a future minor or major release of Argo Workflows.

To determine if you are using a deprecated feature the [`deprecated_feature`](metrics.md#deprecated_feature) metric can help.
This metric will go up for each use of a deprecated feature by the workflow controller.
This means it may go up once or many times for a single event.
If the number is going up the feature is still in use by your system.
If the metric is not present or no longer increasing are no longer using the monitored deprecated features.

## Deprecated features

### `workflow spec.shutdown`

> v4.2 and after

Stopping or terminating a running Workflow by setting `spec.shutdown` directly is deprecated in favour of creating a [WorkflowAction](workflow-actions.md).
The `argo` CLI, the Argo Server, the UI and the CronWorkflow `Replace` concurrency policy already use WorkflowActions; this only affects clients that patch the Workflow themselves, and older versions of the CLI and Server.
The metric increases on every reconciliation of an incomplete Workflow that has `spec.shutdown` set and no `status.shutdown`, so it also counts a Workflow created with `spec.shutdown` set.

### `workflow spec.suspend`

> v4.2 and after

Suspending a running Workflow by setting `spec.suspend` directly is deprecated.
To suspend or resume a running Workflow, use a [WorkflowAction](workflow-actions.md).
The metric increases once each time `spec.suspend` is set on a started Workflow.

To create a Workflow suspended, set `spec.startSuspended: true`.
It only applies when the Workflow is created, whereas the controller also keeps `spec.suspend` in step with a running Workflow's suspension, for older clients.
Setting `spec.suspend` at creation time still works, is not deprecated, and is not counted by the metric.

### `artifact repository configmap`

> v4.2 and after

Artifact repository config maps, and the `configMap` and `key` fields of `artifactRepositoryRef`, are replaced by WorkflowArtifactRepositories.
Create a WorkflowArtifactRepository for each config map key and refer to it with `artifactRepositoryRef.name`.
Name the one you want as the default `default`, in place of the `workflows.argoproj.io/default-artifact-repository` annotation.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: artifact-repositories
  annotations:
    workflows.argoproj.io/default-artifact-repository: my-key
data:
  my-key: |
    s3:
      bucket: my-bucket
      endpoint: s3.amazonaws.com
```

is replaced with two WorkflowArtifactRepositories, one named after the config map key `my-key` and one named `default` for the default key:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: WorkflowArtifactRepository
metadata:
  name: my-key
spec:
  s3:
    bucket: my-bucket
    endpoint: s3.amazonaws.com
---
apiVersion: argoproj.io/v1alpha1
kind: WorkflowArtifactRepository
metadata:
  name: default
spec:
  s3:
    bucket: my-bucket
    endpoint: s3.amazonaws.com
```

and `artifactRepositoryRef` with `key: my-key` is replaced with `name: my-key`.
See [Artifact Repository Ref](artifact-repository-ref.md).

[`argo convert`](cli/argo_convert.md) converts artifact repository config maps and `artifactRepositoryRef` keys for you:

```bash
kubectl get configmap artifact-repositories -n my-ns -o yaml | argo convert - | kubectl apply -f -
argo convert my-workflow.yaml
```

It writes one WorkflowArtifactRepository per config map key, named after the key, and writes the default key a second time as `default`.
It changes `artifactRepositoryRef` with a `key` to `name` set to that key.
It converts config maps named `artifact-repositories` and config maps with the `workflows.argoproj.io/default-artifact-repository` annotation.
It also accepts the `kind: List` that `kubectl get` returns for more than one name.

`argo convert` can't convert everything.
It reports an error for a config map key that isn't a valid resource name, and for a default key that clashes with a key already called `default`.
It leaves an `artifactRepositoryRef` that refers to a config map other than `artifact-repositories`, or that has a `configMap` but no `key`, as it is and prints a warning.
Convert those by hand.

The metric increases once per workflow, for the repository the workflow uses.
A deprecated repository that a WorkflowArtifactRepository named `default` hides is never used, so it is never counted.

### `controller configmap artifactRepository`

> v4.2 and after

The `artifactRepository` in the `workflow-controller-configmap` is replaced by a WorkflowArtifactRepository in the controller's namespace that `artifactRepositoryRef.name` in the same config map names.
Move the value of `artifactRepository` into the `spec` of that WorkflowArtifactRepository.
A WorkflowArtifactRepository named `default` isn't used for this, because it is only the default for its own namespace.
[`argo convert`](cli/argo_convert.md) does this for you, writing the config map without `artifactRepository` but with `artifactRepositoryRef`, and a WorkflowArtifactRepository named after the config map, so that controllers sharing a namespace don't collide.
If `artifactRepositoryRef.name` is already set, `argo convert` keeps it, because that repository is the default in use:

```bash
kubectl get configmap workflow-controller-configmap -n argo -o yaml | argo convert - | kubectl apply -f -
```

Client-side `kubectl apply` only removes fields that are in the `kubectl.kubernetes.io/last-applied-configuration` annotation.
If you installed the config map with `--server-side` or changed it with `kubectl edit`, that annotation doesn't list `artifactRepository`, so the apply leaves it in place.
In that case use `kubectl replace -f -` for the config map, or edit `artifactRepository` out by hand.
If you have only ever changed the config map with `kubectl apply --server-side`, `kubectl apply --server-side --force-conflicts -f -` also removes it.

## Removed features

These features are removed in this version of workflows.
The [`convert`](cli/argo_convert.md) command in the CLI can update your Workflows, WorkflowTemplates, ClusterWorkflowTemplate and CronWorkflows to the modern syntax.

### `cronworkflow schedule`

The spec field `schedule` which takes a single value is replaced by `schedules` which takes a list.
To update this replace the `schedule` with `schedules` as in the following example

```yaml
spec:
  schedule: "30 1 * * *"
```

is replaced with

```yaml
spec:
  schedules:
    - "30 1 * * *"
```

### `synchronization mutex`

The synchronization field `mutex` which takes a single value is replaced by `mutexes` which takes a list.
To update this replace `mutex` with `mutexes` as in the following example

```yaml
synchronization:
  mutex:
    name: foobar
```

is replaced with

```yaml
synchronization:
  mutexes:
    - name: foobar
```

### `synchronization semaphore`

The synchronization field `semaphore` which takes a single value is replaced by `semaphores` which takes a list.
To update this replace `semaphore` with `semaphores` as in the following example

```yaml
synchronization:
  semaphore:
    configMapKeyRef:
      name: my-config
      key: workflow
```

is replaced with

```yaml
synchronization:
  semaphores:
    - configMapKeyRef:
        name: my-config
        key: workflow
```

### `workflow podpriority`

The Workflow spec field `podPriority` which takes a numeric value is deprecated and `podPriorityClassName` should be used instead.
To update this you will need a [PriorityClass](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/#priorityclass) in your cluster and refer to that using `podPriorityClassName`.

This field cannot be updated by the CLI `convert` command.
