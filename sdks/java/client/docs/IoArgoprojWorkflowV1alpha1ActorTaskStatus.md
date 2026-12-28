

# IoArgoprojWorkflowV1alpha1ActorTaskStatus

ActorTaskStatus records how the step of a node whose template is an actor template was given to its actor. It is never set: actor templates are not complete, and can't be used.

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**actorName** | **String** | ActorName is the name of the actor the step was given to. | 
**deadline** | **java.time.Instant** |  |  [optional]
**dispatchedAt** | **java.time.Instant** |  | 
**taskResultUID** | **String** | TaskResultUID is the UID of the WorkflowTaskResult created when the step was given to the actor. Only results that carry it are applied to the node. |  [optional]



