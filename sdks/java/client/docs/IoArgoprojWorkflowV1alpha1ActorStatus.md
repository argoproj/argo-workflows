

# IoArgoprojWorkflowV1alpha1ActorStatus

ActorStatus records an actor the workflow is responsible for.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**checkpoint** | [**IoArgoprojWorkflowV1alpha1ActorCheckpoint**](IoArgoprojWorkflowV1alpha1ActorCheckpoint.md) |  |  [optional]
**image** | **String** | Image is the image the actor was created from, recorded when it is created. An actor&#39;s image never changes. |  [optional]
**key** | **String** | Key is the actor&#39;s key, empty for an actor without a key. |  [optional]
**lastNodeID** | **String** | LastNodeID is the ID of the node that last used the actor. |  [optional]
**name** | **String** | Name is the actor&#39;s runtime name. Each re-creation gets a new name. | 
**resources** | [**IoArgoprojWorkflowV1alpha1ActorResources**](IoArgoprojWorkflowV1alpha1ActorResources.md) |  |  [optional]
**scope** | **String** | Scope is the runtime&#39;s isolation scope the actor runs in: an atespace on Agent Substrate. | 
**state** | **String** | State is the actor&#39;s lifecycle state: Creating, Running, Suspended, Crashed, Deleted, or Released when actorGC Retain left the actor at the workflow&#39;s completion. | 
**stepCount** | **Integer** | StepCount is how many steps have run in the actor so far. It goes back to 0 when the step that created the actor has a retryStrategy and fails, because the actor is then deleted and its key reads as never created. |  [optional]



