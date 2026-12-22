package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// MaxActorKeys is the most keys a workflow's actor steps may use.
// A step that would create the actor of one more key fails.
const MaxActorKeys = 100

// ActorTemplate runs a command or a script in an Agent Substrate actor instead of a pod: a long-lived sandbox that keeps its memory, processes and files from one step to the next.
// Actor templates are available only when the workflow controller has `actors.substrate` in the workflow-controller-configmap; otherwise the controller refuses every actor template, even one that `argo lint` or the Argo Server accepted.
// Without it, don't add one to a WorkflowTemplate that other workflows use: every workflow that references it with `workflowTemplateRef` then fails, even if it doesn't run the actor template.
// `memoize`, `parallelism`, `failFast` and the template fields that only apply to pods are refused, and so are artifacts other than S3, except raw inputs.
// A workflow with an actor template can't set `actor` or `memoize` in `templateDefaults`.
// Beta: can change incompatibly between minor releases.
// See https://argo-workflows.readthedocs.io/en/latest/actor-template/
type ActorTemplate struct {
	// Key names the workflow's actor this step runs in.
	// Each workflow has its own keys, at most 100.
	// Steps that use the same key must run one after another, by `depends` or by steps order.
	// With `image` or `forkFrom`, the step creates the actor if it does not exist and reuses it if it does.
	// Without them, the step reuses the actor, and fails if no step has created it.
	// An actor that a step has run in is not created again if it goes missing: the step then fails.
	// Without `key`, the step runs in a one-off actor, deleted when the step finishes.
	// `argo retry` and `argo resubmit --memoized` refuse to run a step with `key` or `forkFrom` again.
	// `argo retry` also refuses a workflow whose exit handler ran such a step, or that released an actor (`actorGC.strategy: Retain`).
	// `argo resubmit --memoized` also refuses to keep a step that used a key, as the new workflow has none of the old one's actors.
	// `argo resubmit` without `--memoized` always works.
	// +optional
	Key string `json:"key,omitempty" protobuf:"bytes,1,opt,name=key"`

	// ForkFrom starts this step's actor as a copy of the actor of that key, which must differ from `key`.
	// With `key`, the copy becomes that key's actor, or that key's actor is reused if it exists.
	// Without `key`, the copy is a one-off actor.
	// The step fails if no step has created the actor to copy.
	// +optional
	ForkFrom string `json:"forkFrom,omitempty" protobuf:"bytes,2,opt,name=forkFrom"`

	// Image is the image the actor is created from, pinned by digest, as in `name@sha256:<digest>`.
	// If the step reuses an existing actor, it must be the image that actor was created from.
	// It is required when the step has neither `key` nor `forkFrom`, and can't be set with `forkFrom`.
	// +optional
	Image string `json:"image,omitempty" protobuf:"bytes,3,opt,name=image"`

	// Command is the command to run.
	// Nothing looks up an image's entrypoint.
	// +listType=atomic
	Command []string `json:"command" protobuf:"bytes,4,rep,name=command"`

	// Args are the command's arguments, as for a container.
	// +listType=atomic
	// +optional
	Args []string `json:"args,omitempty" protobuf:"bytes,5,rep,name=args"`

	// WorkingDir is the command's working directory, as for a container.
	// +optional
	WorkingDir string `json:"workingDir,omitempty" protobuf:"bytes,6,opt,name=workingDir"`

	// Source is a script, saved to a file whose path is the command's last argument, as for a script template.
	// +optional
	Source string `json:"source,omitempty" protobuf:"bytes,7,opt,name=source"`

	// Env are the environment variables of the command.
	// Only literal values are allowed.
	// +patchMergeKey=name
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=name
	// +optional
	Env []ActorEnvVar `json:"env,omitempty" patchStrategy:"merge" patchMergeKey:"name" protobuf:"bytes,8,rep,name=env"`

	// Resources are the CPU and memory of the actor created from `image`, and can only be set with it.
	// Unset, the actor gets 1 CPU and `1Gi` of memory.
	// The whole size is reserved for the actor for as long as it runs, whether or not the step uses it.
	// +optional
	Resources *ActorResourceRequirements `json:"resources,omitempty" protobuf:"bytes,9,opt,name=resources"`
}

// ActorEnvVar is an environment variable, as for a container but with only a literal value.
type ActorEnvVar struct {
	// Name is the variable's name.
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`

	// Value is the variable's value.
	// +optional
	Value string `json:"value,omitempty" protobuf:"bytes,2,opt,name=value"`
}

// ActorResourceRequirements are the resources of an actor, as for a container but with only limits.
type ActorResourceRequirements struct {
	// Limits are the actor's CPU and memory.
	// +optional
	Limits ActorResourceLimits `json:"limits,omitempty" protobuf:"bytes,1,opt,name=limits"`
}

// ActorResourceLimits are the CPU and memory to give an actor, each more than 0, and at most the largest actor size the workflow controller allows.
type ActorResourceLimits struct {
	// CPU is the actor's CPU.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty" protobuf:"bytes,1,opt,name=cpu"`

	// Memory is the actor's memory.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty" protobuf:"bytes,2,opt,name=memory"`
}

// ActorGC says what happens to a workflow's keyed actors when it completes, or is deleted before that.
// An actor without a key is always deleted when its step finishes.
type ActorGC struct {
	// Strategy is `OnWorkflowCompletion`, the default, or `Retain`.
	// With `OnWorkflowCompletion`, the keyed actors are deleted when the workflow completes.
	// With `Retain`, they are suspended and left in the actor runtime, so they use storage only, and `status.actors` records them as `Released`.
	// Argo never touches a released actor again: nothing deletes it, and no other workflow can use it.
	// `argo retry` refuses a workflow that released an actor.
	// An actor that has crashed can't be suspended: it is left as it is, and stays recorded as `Crashed`.
	// +kubebuilder:validation:Enum="";OnWorkflowCompletion;Retain
	// +optional
	Strategy ActorGCStrategy `json:"strategy,omitempty" protobuf:"bytes,1,opt,name=strategy,casttype=ActorGCStrategy"`
}

// ActorGCStrategy says what happens to a workflow's keyed actors when it completes.
type ActorGCStrategy string

const (
	// ActorGCOnWorkflowCompletion deletes the keyed actors when the workflow completes.
	// It is the default.
	ActorGCOnWorkflowCompletion ActorGCStrategy = "OnWorkflowCompletion"
	// ActorGCRetain suspends the keyed actors when the workflow completes, and leaves them in the actor runtime, released: Argo never touches them again.
	ActorGCRetain ActorGCStrategy = "Retain"
)

// ActorState is the lifecycle state of an actor.
type ActorState string

const (
	ActorCreating  ActorState = "Creating"
	ActorRunning   ActorState = "Running"
	ActorSuspended ActorState = "Suspended"
	ActorCrashed   ActorState = "Crashed"
	ActorDeleted   ActorState = "Deleted"
	// ActorReleased is a keyed actor left suspended when its workflow completed, under actorGC Retain.
	// It is final: Argo never touches the actor again.
	// One that had crashed stays Crashed.
	ActorReleased ActorState = "Released"
)

// ActorStatus records an actor the workflow is responsible for.
// A workflow holds one record per key, which a re-created actor of the key replaces, and one per running actor without a key, dropped when it is deleted.
type ActorStatus struct {
	// Name is the actor's name in the actor runtime.
	// Each re-creation gets a new name.
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`

	// Key is the actor's key, empty for an actor without a key.
	// +optional
	Key string `json:"key,omitempty" protobuf:"bytes,2,opt,name=key"`

	// State is the actor's lifecycle state: `Creating`, `Running`, `Suspended`, `Crashed`, `Deleted`, or `Released` when `actorGC.strategy: Retain` left the actor suspended at the workflow's completion.
	// `Retain` leaves a crashed actor too, whose state stays `Crashed`.
	State ActorState `json:"state" protobuf:"bytes,3,opt,name=state,casttype=ActorState"`

	// StepCount is how many steps have been given to the actor so far, counting each attempt of a retried step.
	// It goes back to 0 when the step that created the actor has a `retryStrategy` and fails, because the actor is then deleted and its key reads as never created.
	// +optional
	StepCount int32 `json:"stepCount,omitempty" protobuf:"varint,4,opt,name=stepCount"`

	// LastNodeID is the ID of the node that uses the actor, or that last used it.
	// +optional
	LastNodeID string `json:"lastNodeID,omitempty" protobuf:"bytes,5,opt,name=lastNodeID"`

	// Checkpoint is set while a retried step holds a checkpoint of the actor.
	// +optional
	Checkpoint *ActorCheckpoint `json:"checkpoint,omitempty" protobuf:"bytes,6,opt,name=checkpoint"`

	// Resources are the actor's CPU and memory, recorded when it is created.
	// `resourcesDuration` counts them for the steps run in the actor.
	// +optional
	Resources *ActorResources `json:"resources,omitempty" protobuf:"bytes,7,opt,name=resources"`

	// Image is the image the actor was created from, or that of the actor it was forked from, recorded when it is created.
	// An actor's image never changes.
	// +optional
	Image string `json:"image,omitempty" protobuf:"bytes,8,opt,name=image"`
}

// ActorResources are an actor's CPU and memory.
type ActorResources struct {
	// CPU is the actor's CPU.
	CPU resource.Quantity `json:"cpu" protobuf:"bytes,1,opt,name=cpu"`

	// Memory is the actor's memory.
	Memory resource.Quantity `json:"memory" protobuf:"bytes,2,opt,name=memory"`
}

// ActorCheckpoint records the checkpoint a retried step restarts from.
type ActorCheckpoint struct {
	// NodeID is the ID of the retried step's Retry node, whose attempts the checkpoint is for.
	NodeID string `json:"nodeID" protobuf:"bytes,1,opt,name=nodeID"`

	// Generation is the actor runtime's generation of the actor snapshot that is the checkpoint, which a failed attempt's actor is reverted to.
	// It is `0` when the actor had run no step before the first attempt: a failed attempt's actor is then deleted and created again.
	// +optional
	Generation int64 `json:"generation,omitempty" protobuf:"varint,2,opt,name=generation"`
}

// ActorTaskStatus records how the step of a node whose template is an actor template was given to its actor.
type ActorTaskStatus struct {
	// ActorName is the name of the actor the step was given to.
	ActorName string `json:"actorName" protobuf:"bytes,1,opt,name=actorName"`

	// TaskResultUID is the UID of the WorkflowTaskResult created when the step was given to the actor.
	// Only results that carry it are applied to the node.
	// +optional
	TaskResultUID types.UID `json:"taskResultUID,omitempty" protobuf:"bytes,2,opt,name=taskResultUID,casttype=k8s.io/apimachinery/pkg/types.UID"`

	// DispatchedAt is when the controller offered the step to `argo-agent`.
	DispatchedAt metav1.Time `json:"dispatchedAt" protobuf:"bytes,3,opt,name=dispatchedAt"`

	// Deadline is the step's absolute deadline, as dispatched.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty" protobuf:"bytes,4,opt,name=deadline"`
}

// ActorTask is what `argo-agent` needs to hand one actor step to its actor.
// Field names follow TaskDispatch where they mean the same thing.
type ActorTask struct {
	// ActorName is the name of the actor that runs the step.
	ActorName string `json:"actorName" protobuf:"bytes,1,opt,name=actorName"`

	// IncludeScriptOutput captures the step's stdout as its result.
	// +optional
	IncludeScriptOutput bool `json:"includeScriptOutput,omitempty" protobuf:"varint,2,opt,name=includeScriptOutput"`

	// Deadline is the step's absolute deadline: the earliest of the workflow deadline (except in the exit handler), the retry strategy's `maxDuration`, the node's start plus the template's `timeout`, and the time the step was offered plus the template's `activeDeadlineSeconds`.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty" protobuf:"bytes,3,opt,name=deadline"`

	// TraceContext is the W3C trace context the step's spans continue.
	// +optional
	TraceContext map[string]string `json:"traceContext,omitempty" protobuf:"bytes,4,rep,name=traceContext"`

	// ProgressPatchTickDuration is how often the step's progress is reported.
	// Progress is not reported when this or `progressFileTickDuration` is unset.
	// +optional
	ProgressPatchTickDuration *metav1.Duration `json:"progressPatchTickDuration,omitempty" protobuf:"bytes,5,opt,name=progressPatchTickDuration"`

	// ProgressFileTickDuration is how often the step's progress file is read.
	// +optional
	ProgressFileTickDuration *metav1.Duration `json:"progressFileTickDuration,omitempty" protobuf:"bytes,6,opt,name=progressFileTickDuration"`
}
