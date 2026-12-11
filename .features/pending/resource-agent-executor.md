Description: Run resource templates in the agent pod with `resource.mode: agent`
Authors: [Isitha Subasinghe](https://github.com/isubasinghe)
Component: General
Issues: 17817

A resource template runs in its own pod, which runs `kubectl` and polls the resource for its conditions.
The resource agent is one process, in the agent pod, that runs all the `mode: agent` resource templates of a Workflow.
It reads the tasks from the `WorkflowTaskSet` and uses informers to watch the resources, not polling.
The new field `resource.mode` selects where a resource template runs: `pod` (the default) or `agent`.
With `mode: agent`, the controller puts the template in the `WorkflowTaskSet` and the Workflow's agent pod runs it.
The service account needs `list`, `watch` and `patch` on each resource, and `manifestFrom` is not supported.
