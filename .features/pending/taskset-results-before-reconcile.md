Description: HTTP and executor-plugin nodes no longer delay the steps and tasks that depend on them
Authors: [ricCap](https://github.com/ricCap)
Component: General
Issues: 17244

When an HTTP or executor-plugin node finishes, the steps and DAG tasks that depend on it now start in the same controller pass that records its result.
Previously they started only on the controller's next pass over the workflow, which could be up to `DEFAULT_REQUEUE_TIME` (10 seconds by default) later.
Nodes that run in a pod already worked this way.
The difference is largest in workflows that chain plugin and pod nodes.
