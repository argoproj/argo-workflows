

# IoArgoprojWorkflowV1alpha1ActorTaskStatus

ActorTaskStatus records the task of a node whose template is an actor template. Beta. See https://argo-workflows.readthedocs.io/en/latest/actor-template/

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**actorName** | **String** | ActorName is the runtime name of the actor the task was handed to. | 
**deadline** | **java.time.Instant** |  |  [optional]
**dispatchedAt** | **java.time.Instant** |  | 
**taskResultUID** | **String** | TaskResultUID is the UID of the WorkflowTaskResult created when the task was handed out. Only results that carry it are applied to the node. |  [optional]



