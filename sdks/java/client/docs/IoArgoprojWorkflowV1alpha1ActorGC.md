

# IoArgoprojWorkflowV1alpha1ActorGC

ActorGC says what happens to a workflow's keyed actors when it completes. An actor without a key is always deleted when its step finishes.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**strategy** | **String** | Strategy is OnWorkflowCompletion, the default, or Retain. With OnWorkflowCompletion, the keyed actors are deleted when the workflow completes. With Retain, they are suspended and released, so they use storage only, and Argo stops tracking them; they are recorded as Released in status.actors. Nothing deletes a released actor, and no other workflow can reuse one. |  [optional]



