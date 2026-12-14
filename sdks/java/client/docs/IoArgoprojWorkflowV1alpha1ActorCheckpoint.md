

# IoArgoprojWorkflowV1alpha1ActorCheckpoint

ActorCheckpoint records the checkpoint a retried step restarts from.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**generation** | **Integer** | Generation is the runtime&#39;s generation of the actor snapshot that is the checkpoint, which a failed attempt&#39;s actor is reverted to. It is 0 when the actor had run no step before the first attempt: a failed attempt&#39;s actor is then deleted and created again. |  [optional]
**nodeID** | **String** | NodeID is the ID of the node the checkpoint was taken for. | 



