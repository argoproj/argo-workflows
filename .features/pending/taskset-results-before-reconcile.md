Description: HTTP and plugin steps no longer delay the steps that follow them
Authors: [ricCap](https://github.com/ricCap)
Component: General
Issues: 17244

When an HTTP or executor-plugin step finishes, the steps that depend on it now start straight away.
Previously they started only on the controller's next pass over the workflow, which could be up to `DEFAULT_REQUEUE_TIME` (10 seconds by default) later.
Container steps already worked this way.
The difference is largest in workflows that chain plugin steps and container steps, where every link in the chain used to wait.

The result of an HTTP or plugin step is now also kept when it has already arrived and the workflow is then stopped, terminated or passes its deadline.
Previously the step was marked failed even though it had finished.
Container steps already behaved this way.
