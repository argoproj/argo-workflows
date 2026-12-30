package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// WorkflowActionType is the type of action to perform on the target workflow
type WorkflowActionType string

const (
	ActionTypeSuspend   WorkflowActionType = "Suspend"
	ActionTypeResume    WorkflowActionType = "Resume"
	ActionTypeStop      WorkflowActionType = "Stop"
	ActionTypeTerminate WorkflowActionType = "Terminate"
	ActionTypeSet       WorkflowActionType = "Set"
	ActionTypeRetry     WorkflowActionType = "Retry"
)

// WorkflowActionPhase is the lifecycle phase of a WorkflowAction
type WorkflowActionPhase string

const (
	WorkflowActionPending   WorkflowActionPhase = "Pending"
	WorkflowActionSucceeded WorkflowActionPhase = "Succeeded"
	WorkflowActionFailed    WorkflowActionPhase = "Failed"
)

// Machine-readable reasons for a Failed WorkflowAction
const (
	WorkflowActionReasonWorkflowNotFound  = "WorkflowNotFound"
	WorkflowActionReasonWorkflowCompleted = "WorkflowCompleted"
	WorkflowActionReasonInvalidAction     = "InvalidAction"
	// WorkflowActionReasonInternalError means the action was valid but could not be carried out, for
	// example because Kubernetes refused a write it needed
	WorkflowActionReasonInternalError = "InternalError"
)

// WorkflowAction requests the workflow controller to perform a lifecycle action on a Workflow.
// The controller applies the action during reconciliation and reports the outcome on status.
// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:resource:shortName=wfa
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.workflowRef.name`
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=`.spec.action`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type WorkflowAction struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata" protobuf:"bytes,1,opt,name=metadata"`
	Spec              WorkflowActionSpec   `json:"spec" protobuf:"bytes,2,opt,name=spec"`
	Status            WorkflowActionStatus `json:"status,omitempty" protobuf:"bytes,3,opt,name=status"`
}

// WorkflowActionRef identifies the target Workflow
type WorkflowActionRef struct {
	// Name of the target Workflow in the same namespace
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`
	// UID optionally pins the target across name reuse: when set, the action fails if the named
	// workflow's UID differs. Leave empty to target whichever workflow currently holds the name.
	UID types.UID `json:"uid,omitempty" protobuf:"bytes,2,opt,name=uid,casttype=k8s.io/apimachinery/pkg/types.UID"`
}

// WorkflowActionSpec is the requested action. It is immutable after creation.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.resume) || self.action == 'Resume'",message="resume parameters require action: Resume"
// +kubebuilder:validation:XValidation:rule="!has(self.stop) || self.action == 'Stop'",message="stop parameters require action: Stop"
// +kubebuilder:validation:XValidation:rule="!has(self.set) || self.action == 'Set'",message="set parameters require action: Set"
// +kubebuilder:validation:XValidation:rule="self.action != 'Set' || has(self.set)",message="action: Set requires set parameters"
// +kubebuilder:validation:XValidation:rule="!has(self.retry) || self.action == 'Retry'",message="retry parameters require action: Retry"
// +kubebuilder:validation:XValidation:rule="!has(self.retry) || !has(self.retry.archived) || !self.retry.archived || (has(self.workflowRef.uid) && size(self.workflowRef.uid) > 0)",message="retry.archived requires workflowRef.uid"
type WorkflowActionSpec struct {
	// WorkflowRef is the target Workflow
	WorkflowRef WorkflowActionRef `json:"workflowRef" protobuf:"bytes,1,opt,name=workflowRef"`
	// Action to perform on the target
	// +kubebuilder:validation:Enum=Suspend;Resume;Stop;Terminate;Set;Retry
	Action WorkflowActionType `json:"action" protobuf:"bytes,2,opt,name=action,casttype=WorkflowActionType"`
	// Resume parameters, only for action: Resume
	Resume *ResumeAction `json:"resume,omitempty" protobuf:"bytes,3,opt,name=resume"`
	// Stop parameters, only for action: Stop
	Stop *StopAction `json:"stop,omitempty" protobuf:"bytes,4,opt,name=stop"`
	// Set parameters, required for action: Set
	Set *SetAction `json:"set,omitempty" protobuf:"bytes,5,opt,name=set"`
	// Retry parameters, only for action: Retry
	Retry *RetryAction `json:"retry,omitempty" protobuf:"bytes,6,opt,name=retry"`
}

// ResumeAllNodesAcknowledgement is the only value ResumeAction.AllNodes accepts. Completing every
// waiting suspend node also completes ones the requester never saw, so the value says so.
const ResumeAllNodesAcknowledgement = "even-ones-i-have-not-seen"

// ResumeAction parameterizes a Resume action. A Resume names what it resumes: the workflow's own
// suspension (workflow), suspend nodes (nodeFieldSelector or allNodes), or both. With none of them
// set, it lifts the workflow's suspension if no suspend node is waiting, and fails otherwise.
// +kubebuilder:validation:XValidation:rule="!has(self.outputParameters) || (has(self.nodeFieldSelector) && size(self.nodeFieldSelector) > 0)",message="outputParameters requires a nodeFieldSelector"
// +kubebuilder:validation:XValidation:rule="!(has(self.allNodes) && size(self.allNodes) > 0 && has(self.nodeFieldSelector) && size(self.nodeFieldSelector) > 0)",message="allNodes cannot be combined with nodeFieldSelector"
type ResumeAction struct {
	// NodeFieldSelector selects the waiting suspend nodes to complete. It leaves the workflow's own
	// suspension in place unless workflow is also set.
	NodeFieldSelector string `json:"nodeFieldSelector,omitempty" protobuf:"bytes,1,opt,name=nodeFieldSelector"`
	// OutputParameters sets raw output parameters on the resumed suspend nodes
	OutputParameters map[string]string `json:"outputParameters,omitempty" protobuf:"bytes,2,rep,name=outputParameters"`
	// Workflow lifts the workflow's own suspension, from a Suspend action, startSuspended or
	// spec.suspend. On its own it leaves suspend nodes waiting.
	Workflow bool `json:"workflow,omitempty" protobuf:"varint,3,opt,name=workflow"`
	// AllNodes completes every suspend node that is waiting when the controller applies the action,
	// including any that started waiting after the action was requested. To ask for that, set it to
	// "even-ones-i-have-not-seen". Prefer nodeFieldSelector, which names the nodes to complete.
	// +kubebuilder:validation:Enum=even-ones-i-have-not-seen
	AllNodes string `json:"allNodes,omitempty" protobuf:"bytes,4,opt,name=allNodes"`
}

// StopAction parameterizes a Stop action
// +kubebuilder:validation:XValidation:rule="!has(self.message) || (has(self.nodeFieldSelector) && size(self.nodeFieldSelector) > 0)",message="message requires a nodeFieldSelector"
type StopAction struct {
	// Message set on the stopped suspended nodes selected by nodeFieldSelector. It has no effect
	// when stopping the whole workflow, so it requires a nodeFieldSelector.
	Message string `json:"message,omitempty" protobuf:"bytes,1,opt,name=message"`
	// NodeFieldSelector selects suspended nodes to fail instead of stopping the whole workflow
	NodeFieldSelector string `json:"nodeFieldSelector,omitempty" protobuf:"bytes,2,opt,name=nodeFieldSelector"`
}

// SetAction parameterizes a Set action, which sets the phase, message or supplied output
// parameters of the active suspend nodes selected by nodeFieldSelector. Without a phase the nodes
// stay suspended, so outputs and a message can be set ahead of a later Resume.
// +kubebuilder:validation:XValidation:rule="has(self.phase) || (has(self.message) && size(self.message) > 0) || (has(self.outputParameters) && size(self.outputParameters) > 0)",message="set requires at least one of phase, message or outputParameters"
type SetAction struct {
	// NodeFieldSelector selects the suspend nodes to set
	// +kubebuilder:validation:MinLength=1
	NodeFieldSelector string `json:"nodeFieldSelector" protobuf:"bytes,1,opt,name=nodeFieldSelector"`
	// Phase to set the selected nodes to. Empty leaves them suspended.
	// +kubebuilder:validation:Enum=Succeeded;Failed;Error
	Phase NodePhase `json:"phase,omitempty" protobuf:"bytes,2,opt,name=phase,casttype=NodePhase"`
	// Message to set on the selected nodes
	Message string `json:"message,omitempty" protobuf:"bytes,3,opt,name=message"`
	// OutputParameters sets supplied (valueFrom.supplied) output parameters of the selected nodes
	OutputParameters map[string]string `json:"outputParameters,omitempty" protobuf:"bytes,4,rep,name=outputParameters"`
}

// RetryAction parameterizes a Retry action, which re-runs the failed nodes of a completed Workflow
// +kubebuilder:validation:XValidation:rule="(has(self.restartSuccessful) && self.restartSuccessful) == (has(self.nodeFieldSelector) && size(self.nodeFieldSelector) > 0)",message="restartSuccessful and nodeFieldSelector must be set together"
type RetryAction struct {
	// RestartSuccessful also re-runs the successful nodes selected by nodeFieldSelector, which it requires
	RestartSuccessful bool `json:"restartSuccessful,omitempty" protobuf:"varint,1,opt,name=restartSuccessful"`
	// NodeFieldSelector selects the successful nodes to re-run. It requires restartSuccessful.
	NodeFieldSelector string `json:"nodeFieldSelector,omitempty" protobuf:"bytes,2,opt,name=nodeFieldSelector"`
	// Parameters overrides the Workflow's arguments, by parameter name
	Parameters map[string]string `json:"parameters,omitempty" protobuf:"bytes,3,rep,name=parameters"`
	// Archived retries a Workflow that is no longer in the cluster, by recreating it from the archive.
	// It requires workflowRef.uid, the UID of the archived Workflow.
	Archived bool `json:"archived,omitempty" protobuf:"varint,4,opt,name=archived"`
}

// WorkflowActionStatus is the observed outcome of the action
type WorkflowActionStatus struct {
	// Phase of the action: Pending, Succeeded or Failed. Empty means Pending.
	Phase WorkflowActionPhase `json:"phase,omitempty" protobuf:"bytes,1,opt,name=phase,casttype=WorkflowActionPhase"`
	// Reason is a machine-readable reason for a Failed phase
	Reason string `json:"reason,omitempty" protobuf:"bytes,2,opt,name=reason"`
	// Message is a human-readable elaboration of Reason
	Message string `json:"message,omitempty" protobuf:"bytes,3,opt,name=message"`
	// CompletionTime is when the action reached a terminal phase
	CompletionTime *metav1.Time `json:"completionTime,omitempty" protobuf:"bytes,4,opt,name=completionTime"`
	// ResultingWorkflow is the Workflow a Retry recreated from the archive
	ResultingWorkflow *WorkflowActionRef `json:"resultingWorkflow,omitempty" protobuf:"bytes,5,opt,name=resultingWorkflow"`
}

// Fulfilled returns whether the action has reached a terminal phase
func (s WorkflowActionStatus) Fulfilled() bool {
	return s.Phase == WorkflowActionSucceeded || s.Phase == WorkflowActionFailed
}

// WorkflowActionList is a list of WorkflowAction resources.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type WorkflowActionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata" protobuf:"bytes,1,opt,name=metadata"`
	Items           []WorkflowAction `json:"items" protobuf:"bytes,2,rep,name=items"`
}
