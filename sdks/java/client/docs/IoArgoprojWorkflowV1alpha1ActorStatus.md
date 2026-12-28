

# IoArgoprojWorkflowV1alpha1ActorStatus

ActorStatus records an actor the workflow is responsible for. A workflow holds one record per key, which a re-created actor of the key replaces, and one per running actor without a key, dropped when it is deleted. It is never set: actor templates are not complete, and can't be used.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**checkpoint** | [**IoArgoprojWorkflowV1alpha1ActorCheckpoint**](IoArgoprojWorkflowV1alpha1ActorCheckpoint.md) |  |  [optional]
**image** | **String** | Image is the image the actor was created from, or that of the actor it was forked from, recorded when it is created. An actor&#39;s image never changes. |  [optional]
**key** | **String** | Key is the actor&#39;s key, empty for an actor without a key. |  [optional]
**lastNodeID** | **String** | LastNodeID is the ID of the node that uses the actor, or that last used it. |  [optional]
**name** | **String** | Name is the actor&#39;s name in the actor runtime. Each re-creation gets a new name. | 
**resources** | [**IoArgoprojWorkflowV1alpha1ActorResources**](IoArgoprojWorkflowV1alpha1ActorResources.md) |  |  [optional]
**state** | **String** | State is the actor&#39;s lifecycle state: &#x60;Creating&#x60;, &#x60;Running&#x60;, &#x60;Suspended&#x60;, &#x60;Crashed&#x60;, &#x60;Deleted&#x60;, or &#x60;Released&#x60; when &#x60;actorGC.strategy: Retain&#x60; left the actor suspended at the workflow&#39;s completion. &#x60;Retain&#x60; leaves a crashed actor too, whose state stays &#x60;Crashed&#x60;. | 
**stepCount** | **Integer** | StepCount is how many steps have been given to the actor so far, counting each attempt of a retried step. It goes back to 0 when the step that created the actor has a &#x60;retryStrategy&#x60; and fails, because the actor is then deleted and its key reads as never created. |  [optional]



