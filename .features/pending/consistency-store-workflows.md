Description: The controller checks that its workflow and pod informers have caught up with its own writes using client-go's ConsistencyStore
Authors: [Alan Clucas](https://github.com/Joibel)
Component: General
Issues: 18154

Before it reconciles or archives a workflow, the workflow controller checks that its informer cache has seen the controller's own last update of that workflow, so it doesn't act on an older copy.
With the client-go `AtomicFIFO` feature gate on, which is the default, the controller makes that check with client-go's `ConsistencyStore`.
It also checks that its pod informer has seen the pods it created for the workflow, and its own label and finalizer changes to them, so a reconcile doesn't miss a pod the controller has just created.
With `KUBE_FEATURE_AtomicFIFO=false` set on the `workflow-controller` Deployment, it uses its own resource version check instead, as earlier versions did, and doesn't check pods.
With the gate on, the controller also runs its own workflow check alongside `ConsistencyStore` and counts any disagreement in the `consistency_store_disagreements_total` metric; please report a disagreement to the Argo Workflows project.
The `consistency_store_not_ready_total` and `consistency_store_time_to_ready` metrics show how often the workflow and pod informers are behind and how long they take to catch up.
Either way, the controller still rejects a stale copy of a completed workflow.
