

# IoArgoprojWorkflowV1alpha1ActorGC

ActorGC says what happens to a workflow's keyed actors when it completes, or is deleted before that. An actor without a key is always deleted when its step finishes. It has no effect: actor templates are not complete, and can't be used.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**strategy** | **String** | Strategy is &#x60;OnWorkflowCompletion&#x60;, the default, or &#x60;Retain&#x60;. With &#x60;OnWorkflowCompletion&#x60;, the keyed actors are deleted when the workflow completes. With &#x60;Retain&#x60;, they are suspended and left in the actor runtime, so they use storage only, and &#x60;status.actors&#x60; records them as &#x60;Released&#x60;. Argo never touches a released actor again: nothing deletes it, and no other workflow can use it. An actor that has crashed can&#39;t be suspended: it is left as it is, and stays recorded as &#x60;Crashed&#x60;. |  [optional]



