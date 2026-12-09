Description: Requeue a workflow promptly when an actor step's task result is finalized (experimental, not yet usable)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 00000

Groundwork for actor templates, which are not yet functional: validation still refuses every template with `actor:`.
An actor step has no pod, so its finalized task result alone completes it.
Once actor templates run, with `COMPLETED_REQUEUE_TIME_MS` set the workflow is requeued after the completion delay when an actor step's task result is finalized, instead of waiting for the normal requeue.
