

# IoArgoprojWorkflowV1alpha1ActorTemplate

ActorTemplate runs a command or a script in an Agent Substrate actor instead of a pod: a long-lived sandbox that keeps its memory, processes and files from one step to the next. Actor templates are available only when the workflow controller has `actors.substrate` in the workflow-controller-configmap; otherwise the controller refuses every actor template, even one that `argo lint` or the Argo Server accepted. Without it, don't add one to a WorkflowTemplate that other workflows use: every workflow that references it with `workflowTemplateRef` then fails, even if it doesn't run the actor template. `memoize`, `parallelism`, `failFast` and the template fields that only apply to pods are refused, and so are artifacts other than S3, except raw inputs. A workflow with an actor template can't set `actor` or `memoize` in `templateDefaults`. Beta: can change incompatibly between minor releases. See https://argo-workflows.readthedocs.io/en/latest/actor-template/

## Properties

Name | Type | Description | Notes
------------ | ------------- | ------------- | -------------
**args** | **List&lt;String&gt;** | Args are the command&#39;s arguments, as for a container. |  [optional]
**command** | **List&lt;String&gt;** | Command is the command to run. Nothing looks up an image&#39;s entrypoint. | 
**env** | [**List&lt;IoArgoprojWorkflowV1alpha1ActorEnvVar&gt;**](IoArgoprojWorkflowV1alpha1ActorEnvVar.md) | Env are the environment variables of the command. Only literal values are allowed. |  [optional]
**forkFrom** | **String** | ForkFrom starts this step&#39;s actor as a copy of the actor of that key, which must differ from &#x60;key&#x60;. With &#x60;key&#x60;, the copy becomes that key&#39;s actor, or that key&#39;s actor is reused if it exists. Without &#x60;key&#x60;, the copy is a one-off actor. The step fails if no step has created the actor to copy. |  [optional]
**image** | **String** | Image is the image the actor is created from, pinned by digest, as in &#x60;name@sha256:&lt;digest&gt;&#x60;. If the step reuses an existing actor, it must be the image that actor was created from. It is required when the step has neither &#x60;key&#x60; nor &#x60;forkFrom&#x60;, and can&#39;t be set with &#x60;forkFrom&#x60;. |  [optional]
**key** | **String** | Key names the workflow&#39;s actor this step runs in. Each workflow has its own keys, at most 100. Steps that use the same key must run one after another, by &#x60;depends&#x60; or by steps order. With &#x60;image&#x60; or &#x60;forkFrom&#x60;, the step creates the actor if it does not exist and reuses it if it does. Without them, the step reuses the actor, and fails if no step has created it. An actor that a step has run in is not created again if it goes missing: the step then fails. Without &#x60;key&#x60;, the step runs in a one-off actor, deleted when the step finishes. &#x60;argo retry&#x60; and &#x60;argo resubmit --memoized&#x60; refuse to run a step with &#x60;key&#x60; or &#x60;forkFrom&#x60; again. &#x60;argo retry&#x60; also refuses a workflow whose exit handler ran such a step, or that released an actor (&#x60;actorGC.strategy: Retain&#x60;). &#x60;argo resubmit --memoized&#x60; also refuses to keep a step that used a key, as the new workflow has none of the old one&#39;s actors. &#x60;argo resubmit&#x60; without &#x60;--memoized&#x60; always works. |  [optional]
**resources** | [**IoArgoprojWorkflowV1alpha1ActorResourceRequirements**](IoArgoprojWorkflowV1alpha1ActorResourceRequirements.md) |  |  [optional]
**source** | **String** | Source is a script, saved to a file whose path is the command&#39;s last argument, as for a script template. |  [optional]
**workingDir** | **String** | WorkingDir is the command&#39;s working directory, as for a container. |  [optional]



