

# IoArgoprojWorkflowV1alpha1ActorCheckpoint

ActorCheckpoint records the checkpoint a retried step restarts from. It is never set: actor templates are not complete, and can't be used.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**generation** | **Integer** | Generation is the actor runtime&#39;s generation of the actor snapshot that is the checkpoint, which a failed attempt&#39;s actor is reverted to. It is &#x60;0&#x60; when the actor had run no step before the first attempt: a failed attempt&#39;s actor is then deleted and created again. |  [optional]
**nodeID** | **String** | NodeID is the ID of the retried step&#39;s Retry node, whose attempts the checkpoint is for. | 



