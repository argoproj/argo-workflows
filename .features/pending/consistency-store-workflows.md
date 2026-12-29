Description: The controller checks that its workflow informer has caught up with its own writes using client-go's ConsistencyStore
Authors: [Alan Clucas](https://github.com/Joibel)
Component: General
Issues: 18154

Before it reconciles or archives a workflow, the workflow controller checks that its informer cache has seen the controller's own last update of that workflow, so it doesn't act on an older copy.
With the client-go `AtomicFIFO` feature gate on, which is the default, the controller makes that check with client-go's `ConsistencyStore`.
With `KUBE_FEATURE_AtomicFIFO=false` set on the `workflow-controller` Deployment, it uses its own resource version check instead, as earlier versions did.
With the gate on, the controller also runs its own check alongside `ConsistencyStore` and counts any disagreement in the `consistency_store_disagreements_total` metric; please report a disagreement to the Argo Workflows project.
The `consistency_store_not_ready_total` and `consistency_store_time_to_ready` metrics show how often the informer is behind and how long it takes to catch up.
Either way, the controller still rejects a stale copy of a completed workflow.
