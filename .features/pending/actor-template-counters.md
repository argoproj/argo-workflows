Description: Count actor steps in parallelism, failFast and resourcesDuration (experimental, not yet usable)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 00000

Groundwork for actor templates, which are not yet functional: validation still refuses every template with `actor:`.
Once they run, an actor step counts towards workflow and template `parallelism` once its task is handed to its actor, a failed actor step stops a `failFast` template, and an actor step adds its actor's CPU and memory times its running time to `resourcesDuration`.
