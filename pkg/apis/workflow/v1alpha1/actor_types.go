package v1alpha1

import (
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// ActorTemplate runs a command in an Agent Substrate actor instead of a pod.
// An actor keeps its memory, files and processes from one step to the next.
// Actor templates are available only when the workflow controller is
// configured with Agent Substrate (`actors.substrate` in
// workflow-controller-configmap); otherwise a workflow with one is refused.
// Beta: may change in incompatible ways in future minor releases. See
// https://argo-workflows.readthedocs.io/en/latest/actor-template/
type ActorTemplate struct {
	// Key names the workflow's actor this step runs in. Keys are scoped to
	// one workflow. With Image or ForkFrom, the step creates the actor if it
	// does not exist and reuses it if it does. Without them, the step reuses
	// the actor, and fails if no step has created it. Without Key, the step
	// runs in a one-off actor, deleted when the step finishes.
	// +optional
	Key string `json:"key,omitempty" protobuf:"bytes,1,opt,name=key"`

	// ForkFrom starts this step's actor as a copy of the actor of that key.
	// With Key, the copy becomes that key's actor, or that key's actor is
	// reused if it exists. Without Key, the copy is a one-off actor.
	// +optional
	ForkFrom string `json:"forkFrom,omitempty" protobuf:"bytes,2,opt,name=forkFrom"`

	// Image is the image the actor is created from. It is required when the
	// step has neither Key nor ForkFrom, and can't be set with ForkFrom.
	// +optional
	Image string `json:"image,omitempty" protobuf:"bytes,3,opt,name=image"`

	// Command is the command to run. Nothing looks up an image's entrypoint.
	// +listType=atomic
	Command []string `json:"command" protobuf:"bytes,4,rep,name=command"`

	// Args are the command's arguments, as for a container.
	// +listType=atomic
	// +optional
	Args []string `json:"args,omitempty" protobuf:"bytes,5,rep,name=args"`

	// WorkingDir is the command's working directory, as for a container.
	// +optional
	WorkingDir string `json:"workingDir,omitempty" protobuf:"bytes,6,opt,name=workingDir"`

	// Source is a script, saved to a file whose path is the command's last
	// argument, as for a script template.
	// +optional
	Source string `json:"source,omitempty" protobuf:"bytes,7,opt,name=source"`

	// Env are the environment variables of the command. Only literal values
	// are allowed.
	// +patchMergeKey=name
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=name
	// +optional
	Env []apiv1.EnvVar `json:"env,omitempty" patchStrategy:"merge" patchMergeKey:"name" protobuf:"bytes,8,rep,name=env"`

	// Resources are the actor's CPU and memory, used when the actor is
	// created from Image. Only cpu and memory are allowed.
	// +optional
	Resources apiv1.ResourceRequirements `json:"resources,omitempty" protobuf:"bytes,9,opt,name=resources"`
}

// ActorGC says what happens to a workflow's keyed actors when it completes.
// An actor without a key is always deleted when its step finishes.
// Beta. See https://argo-workflows.readthedocs.io/en/latest/actor-template/
type ActorGC struct {
	// Strategy is OnWorkflowCompletion, the default: the keyed actors are
	// deleted when the workflow completes. Or Retain: they are suspended and
	// released, so they use storage only, and Argo stops tracking them; they
	// are recorded as Released in status.actors. Nothing deletes a released
	// actor, released actors are not counted against actors.limits, and no
	// other workflow can reuse one.
	// +kubebuilder:validation:Enum="";OnWorkflowCompletion;Retain
	// +optional
	Strategy ActorGCStrategy `json:"strategy,omitempty" protobuf:"bytes,1,opt,name=strategy,casttype=ActorGCStrategy"`
}

// ActorGCStrategy says what happens to a workflow's keyed actors when it
// completes.
type ActorGCStrategy string

const (
	// ActorGCOnWorkflowCompletion deletes the keyed actors when the workflow
	// completes. It is the default.
	ActorGCOnWorkflowCompletion ActorGCStrategy = "OnWorkflowCompletion"
	// ActorGCRetain suspends and releases the keyed actors when the workflow
	// completes: Argo stops tracking them, and nothing deletes them.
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
	// ActorReleased is a keyed actor left suspended when its workflow
	// completed, under actorGC Retain. Argo no longer tracks it.
	ActorReleased ActorState = "Released"
)

// ActorStatus records an actor the workflow is responsible for.
// Beta. See https://argo-workflows.readthedocs.io/en/latest/actor-template/
type ActorStatus struct {
	// Name is the actor's runtime name. Each re-creation gets a new name.
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`

	// Key is the actor's key, empty for an actor without a key.
	// +optional
	Key string `json:"key,omitempty" protobuf:"bytes,2,opt,name=key"`

	// Scope is the runtime's isolation scope the actor runs in: an
	// atespace on Agent Substrate.
	Scope string `json:"scope" protobuf:"bytes,3,opt,name=scope"`

	// State is the actor's lifecycle state: Creating, Running, Suspended,
	// Crashed, Deleted, or Released when actorGC Retain left the actor at
	// the workflow's completion.
	State ActorState `json:"state" protobuf:"bytes,4,opt,name=state,casttype=ActorState"`

	// StepCount is how many steps have run in the actor so far.
	// +optional
	StepCount int32 `json:"stepCount,omitempty" protobuf:"varint,5,opt,name=stepCount"`

	// LastNodeID is the ID of the node that last used the actor.
	// +optional
	LastNodeID string `json:"lastNodeID,omitempty" protobuf:"bytes,6,opt,name=lastNodeID"`

	// Checkpoint is set while a retried step holds a checkpoint of the actor.
	// +optional
	Checkpoint *ActorCheckpoint `json:"checkpoint,omitempty" protobuf:"bytes,7,opt,name=checkpoint"`

	// Resources are the actor's CPU and memory, recorded when it is
	// created. resourcesDuration counts them for the steps run in the actor.
	// +optional
	Resources *ActorResources `json:"resources,omitempty" protobuf:"bytes,8,opt,name=resources"`

	// Image is the image the actor was created from, recorded when it is
	// created. An actor's image never changes.
	// +optional
	Image string `json:"image,omitempty" protobuf:"bytes,9,opt,name=image"`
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
	// NodeID is the ID of the node the checkpoint was taken for.
	NodeID string `json:"nodeID" protobuf:"bytes,1,opt,name=nodeID"`

	// Generation is the runtime's generation of the actor snapshot that is
	// the checkpoint, which a failed attempt's actor is reverted to.
	// It is 0 when the actor had run no step before the first attempt:
	// a failed attempt's actor is then deleted and created again.
	// +optional
	Generation int64 `json:"generation,omitempty" protobuf:"varint,2,opt,name=generation"`
}

// ActorTaskStatus records the task of a node whose template is an actor
// template. Beta. See https://argo-workflows.readthedocs.io/en/latest/actor-template/
type ActorTaskStatus struct {
	// ActorName is the runtime name of the actor the task was handed to.
	ActorName string `json:"actorName" protobuf:"bytes,1,opt,name=actorName"`

	// TaskResultUID is the UID of the WorkflowTaskResult created when the
	// task was handed out. Only results that carry it are applied to the node.
	// +optional
	TaskResultUID types.UID `json:"taskResultUID,omitempty" protobuf:"bytes,2,opt,name=taskResultUID,casttype=k8s.io/apimachinery/pkg/types.UID"`

	// DispatchedAt is when the task was handed out.
	DispatchedAt metav1.Time `json:"dispatchedAt" protobuf:"bytes,3,opt,name=dispatchedAt"`

	// Deadline is the task's absolute deadline, as dispatched.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty" protobuf:"bytes,4,opt,name=deadline"`
}

// ActorTask is what argo-agent needs to hand one actor step to its actor.
// Field names follow TaskDispatch where they mean the same thing.
// Beta. See https://argo-workflows.readthedocs.io/en/latest/actor-template/
type ActorTask struct {
	// ActorName is the runtime name of the actor that runs the task.
	ActorName string `json:"actorName" protobuf:"bytes,1,opt,name=actorName"`

	// Scope is the runtime's isolation scope the actor runs in, copied from
	// its record in status.actors: an atespace on Agent Substrate. argo-agent
	// hands the task only to an actor whose token names this scope.
	Scope string `json:"scope" protobuf:"bytes,8,opt,name=scope"`

	// IncludeScriptOutput captures the task's stdout as its result.
	// +optional
	IncludeScriptOutput bool `json:"includeScriptOutput,omitempty" protobuf:"varint,2,opt,name=includeScriptOutput"`

	// Deadline is the task's absolute deadline: the earliest of the workflow
	// deadline (except for exit handler tasks), the retry strategy's
	// maxDuration, the node's start plus the template's timeout, and the
	// time the task was offered plus the template's activeDeadlineSeconds.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty" protobuf:"bytes,3,opt,name=deadline"`

	// GracePeriod is how long the task has to stop once interrupted, before
	// it is killed.
	// +optional
	GracePeriod *metav1.Duration `json:"gracePeriod,omitempty" protobuf:"bytes,4,opt,name=gracePeriod"`

	// TraceContext is the W3C trace context the task's spans continue.
	// +optional
	TraceContext map[string]string `json:"traceContext,omitempty" protobuf:"bytes,5,rep,name=traceContext"`

	// ProgressPatchTickDuration is how often the task's progress is reported.
	// Progress is not reported when this or ProgressFileTickDuration is unset.
	// +optional
	ProgressPatchTickDuration *metav1.Duration `json:"progressPatchTickDuration,omitempty" protobuf:"bytes,6,opt,name=progressPatchTickDuration"`

	// ProgressFileTickDuration is how often the task's progress file is read.
	// +optional
	ProgressFileTickDuration *metav1.Duration `json:"progressFileTickDuration,omitempty" protobuf:"bytes,7,opt,name=progressFileTickDuration"`
}
