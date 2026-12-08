Description: HTTP and executor-plugin nodes no longer delay the steps and tasks that depend on them
Authors: [ricCap](https://github.com/ricCap)
Component: General
Issues: 17244

When an HTTP or executor-plugin node finishes, the steps and DAG tasks that depend on it now start straight away.
Previously they started only on the controller's next pass over the workflow, which could be up to `DEFAULT_REQUEUE_TIME` (10 seconds by default) later.
Nodes that run in a pod already worked this way.
The difference is largest in workflows that chain plugin and pod nodes.

The result of an HTTP or executor-plugin node is now also kept when it has already arrived and the workflow is then stopped, terminated or passes its deadline.
Previously the node was marked failed even though it had finished.
Nodes that run in a pod already behaved this way.
