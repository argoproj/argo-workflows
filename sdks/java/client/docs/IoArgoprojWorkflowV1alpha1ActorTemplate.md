

# IoArgoprojWorkflowV1alpha1ActorTemplate

ActorTemplate runs a command in an Agent Substrate actor instead of a pod. An actor keeps its memory, files and processes from one step to the next. Actor templates are available only when the workflow controller is configured with Agent Substrate (`actors.substrate` in workflow-controller-configmap); otherwise a workflow with one is refused. Beta: may change in incompatible ways in future minor releases. See https://argo-workflows.readthedocs.io/en/latest/actor-template/

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**args** | **List&lt;String&gt;** | Args are the command&#39;s arguments, as for a container. |  [optional]
**command** | **List&lt;String&gt;** | Command is the command to run. Nothing looks up an image&#39;s entrypoint. | 
**env** | [**List&lt;io.kubernetes.client.openapi.models.V1EnvVar&gt;**](io.kubernetes.client.openapi.models.V1EnvVar.md) | Env are the environment variables of the command. Only literal values are allowed. |  [optional]
**forkFrom** | **String** | ForkFrom starts this step&#39;s actor as a copy of the actor of that key. With Key, the copy becomes that key&#39;s actor, or that key&#39;s actor is reused if it exists. Without Key, the copy is a one-off actor. |  [optional]
**image** | **String** | Image is the image the actor is created from. It is required when the step has neither Key nor ForkFrom, and can&#39;t be set with ForkFrom. |  [optional]
**key** | **String** | Key names the workflow&#39;s actor this step runs in. Keys are scoped to one io.argoproj.workflow.v1alpha1. With Image or ForkFrom, the step creates the actor if it does not exist and reuses it if it does. Without them, the step reuses the actor, and fails if no step has created it. Without Key, the step runs in a one-off actor, deleted when the step finishes. |  [optional]
**resources** | [**io.kubernetes.client.openapi.models.V1ResourceRequirements**](io.kubernetes.client.openapi.models.V1ResourceRequirements.md) |  |  [optional]
**source** | **String** | Source is a script, saved to a file whose path is the command&#39;s last argument, as for a script template. |  [optional]
**workingDir** | **String** | WorkingDir is the command&#39;s working directory, as for a container. |  [optional]



