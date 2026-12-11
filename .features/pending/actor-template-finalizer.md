Description: Clean up a workflow's actors through a finalizer when it completes (experimental, not yet usable)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 00000

Groundwork for actor templates, which are not yet functional: validation still refuses every template with `actor:`.
Once actor templates run, a workflow that created an actor keeps the `workflows.argoproj.io/actors` finalizer until its actors are deleted, or, with `spec.actorGC.strategy: Retain`, its keyed actors are suspended and released.
