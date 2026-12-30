# Suspending

Workflows can be suspended by

```bash
argo suspend WORKFLOW
```

Or by specifying a `suspend` step on the workflow:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: suspend-template-
spec:
  entrypoint: suspend
  templates:
  - name: suspend
    steps:
    - - name: build
        template: hello-world
    - - name: approve
        template: approve
    - - name: delay
        template: delay
    - - name: release
        template: hello-world

  - name: approve
    suspend: {}

  - name: delay
    suspend:
      duration: "20"    # Must be a string. Default unit is seconds. Could also be a Duration, e.g.: "2m", "6h"

  - name: hello-world
    container:
      image: busybox
      command: [echo]
      args: ["hello world"]
```

Once suspended, a Workflow will not schedule any new steps until it is resumed.
Resume a Workflow that you suspended with `argo suspend` manually with:

```bash
argo resume WORKFLOW
```

A suspend template makes its node wait, without suspending the rest of the Workflow.
Resume the node by naming it:

```bash
argo resume WORKFLOW --node-field-selector displayName=approve
```

While suspend nodes are waiting, `argo resume WORKFLOW` on its own fails and prints the command that resumes each of them.
A node also resumes automatically with a `duration` limit, as in the example above.
