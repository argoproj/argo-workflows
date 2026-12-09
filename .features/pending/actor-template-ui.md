Description: Show actor steps in the UI graph and argo get, and say their logs are not available (experimental, not yet usable)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: UI
Issues: 00000

Groundwork for actor templates, which are not yet functional: validation still refuses every template with `actor:`.
Once they run, actor steps appear in the workflow graph and in `argo get`.
An actor step runs in no pod and its logs are not archived, so `argo logs` and the UI's log viewer say its logs are not available instead of showing an empty stream.
