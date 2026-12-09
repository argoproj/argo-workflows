Description: Refuse argo retry and resubmit --memoized for actor steps they cannot re-run (experimental, not yet usable)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: CLI
Issues: 00000

Groundwork for actor templates, which are not yet functional: validation still refuses every template with `actor:`.
Once they run, `argo retry` and `argo resubmit --memoized` refuse to re-run an actor step with `key` or `forkFrom`, which needs an actor that is gone once the workflow completes, and suggest `argo resubmit`.
An actor step with neither gets a fresh actor, as a pod step gets a new pod.
A memoized resubmit keeps completed actor steps as placeholders, as it does pods.
