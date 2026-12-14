Description: Show actors and actor step logs in the UI and argo get (beta)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: UI
Issues: 17931

`argo get` lists a workflow's actors, from `status.actors`, with their key, state, scope, step count and the node that last used them, and the UI shows them in the workflow summary.
The UI's node panel of an actor step shows the name of its actor, also once a one-off actor's record has left `status.actors`, and its key, and says that actor steps have no live logs, pointing to the step's archived logs when there are some.
