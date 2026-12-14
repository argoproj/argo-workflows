

# IoArgoprojWorkflowV1alpha1ActorCheckpoint

ActorCheckpoint records the checkpoint a retried step restarts from.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**id** | **String** | ID is the runtime&#39;s generation of the actor snapshot that is the checkpoint, in decimal, which a failed attempt&#39;s actor is reverted to. It is empty when the actor had run no step before the first attempt: a failed attempt&#39;s actor is then deleted and created again. | 
**nodeID** | **String** | NodeID is the ID of the node the checkpoint was taken for. | 



