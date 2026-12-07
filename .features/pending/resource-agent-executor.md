Description: Add the executor code for a resource agent that runs all the resource tasks of a workflow in one process
Authors: [Isitha Subasinghe](https://github.com/isubasinghe)
Component: General
Issues: 17817

A resource template runs in its own pod, which runs `kubectl` and polls the resource for its conditions.
The resource agent is one process that runs all the resource tasks of a workflow.
It reads the tasks from the `WorkflowTaskSet` and uses informers to watch the resources, not polling.
This release adds only the executor code: the controller does not start the agent, so resource templates run as before.
