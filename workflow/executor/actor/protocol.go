// Package actor is `argoexec actor`, the executor inside an Agent Substrate
// actor, and the HTTP protocol it speaks with the workflow's argo-agent.
//
// The executor pulls tasks: nothing sends a request into the actor. It
// long-polls argo-agent for its next task, runs each through
// executor.ActorRole, long-polls for the task's interruption while it runs,
// and writes the task's result and progress through argo-agent, which
// writes the task's WorkflowTaskResult. Substrate's egress gateway carries
// every request and replaces its Authorization header with a token naming
// the actor, so the executor sends only a placeholder.
package actor

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// Headers every request to argo-agent carries.
const (
	// ProtocolHeader carries ProtocolVersion. argo-agent refuses a version
	// it doesn't support, with 400 Bad Request saying so.
	ProtocolHeader = "X-Argo-Actor-Protocol"
	// ProtocolVersion is bumped only on a change that breaks either side.
	ProtocolVersion = "1"
	// PlaceholderAuthorization is the Authorization header the executor
	// sends. The egress gateway replaces a header that is present with its
	// own token naming the actor, but adds none to a request without one.
	PlaceholderAuthorization = "Bearer argo-actor-placeholder"
)

// MaxBodyBytes is the largest request argo-agent reads: a little more than
// the API server takes, so no result that could be stored is refused.
const MaxBodyBytes = 4 << 20

// DefaultGracePeriod is the executor's grace period. argo-agent signs a
// task's artifact URLs for that long after its deadline, and a little longer
// for its outputs.
const DefaultGracePeriod = actors.GracePeriod

// Endpoints argo-agent serves, relative to its base URL. {nodeID} is the
// task's node ID, path-escaped.
const (
	// TaskPath is GET: the actor's next task. A long poll: argo-agent
	// answers 200 OK with a Task as soon as it has one for the actor, or
	// 204 No Content once WaitParam has passed without one. A task stays
	// on offer until its result is written, so after a restart argo-agent
	// offers a task again that the executor may already have run. The
	// executor asks only once it runs no task and has tried to write any
	// result it still has (ResultPath).
	TaskPath = "/actor/v1/task"
	// ControlPath is GET: whether the task was interrupted. A long poll:
	// argo-agent answers 410 Gone as soon as the controller interrupts the
	// task by taking it out of the task set, 404 Not Found if the task is
	// not the actor's, and 204 No Content once WaitParam has passed. The
	// executor treats 404 and 410 as interrupted.
	ControlPath = "/actor/v1/tasks/{nodeID}/control"
	// ResultPath is PUT, with a ResultRequest: the task's final result,
	// which completes it. 2xx means written. The executor retries 429 Too
	// Many Requests, any 5xx and a failed connection. 409 Conflict, for a
	// task whose node is already fulfilled or isn't the actor's, is final
	// unless argo-agent offers the task again. A result not written for any
	// other reason is sent again each time before the executor asks for a
	// task, and for the first minute it asks for none while argo-agent still
	// can't be reached or answers 429 or 5xx. 413 Content Too Large and 422
	// Unprocessable Content mean this result can never be stored: the
	// executor writes a short one in its place. An interrupted task's final
	// result is still taken.
	ResultPath = "/actor/v1/tasks/{nodeID}/result"
	// ProgressPath is PUT, with a ProgressRequest: the task's progress.
	// Answers as ResultPath.
	ProgressPath = "/actor/v1/tasks/{nodeID}/progress"
	// WaitParam is the query parameter of a long poll: how long argo-agent
	// may hold the request, as a Go duration (time.ParseDuration).
	WaitParam = "wait"
	// NodeIDPlaceholder is replaced in a task's path by its node ID.
	NodeIDPlaceholder = "{nodeID}"
)

// ReadyzPath is served by the executor itself, on its listen address.
const ReadyzPath = actors.ReadyzPath

// Task is one task argo-agent hands an actor: the template to run, and
// the per-task values a pod's executor would read from its environment
// (executor.TaskConfig). Times are absolute, so a task whose actor was
// suspended still stops at its deadline once resumed.
type Task struct {
	// NodeID is the task's node, which identifies the attempt: a retry is
	// another node.
	NodeID       string    `json:"nodeID"`
	WorkflowName string    `json:"workflowName"`
	WorkflowUID  types.UID `json:"workflowUID"`
	// Template is the container or script template to run, as a pod's
	// executor gets it, but with pre-signed HTTP URLs for its S3
	// artifacts, and, when it archives its logs, the URL of main's log as
	// its archive location (which it otherwise has none of).
	Template            wfv1.Template `json:"template"`
	IncludeScriptOutput bool          `json:"includeScriptOutput,omitempty"`
	// Deadline is when the task is stopped: the controller's one absolute
	// deadline, which already includes the template's activeDeadlineSeconds.
	Deadline *metav1.Time `json:"deadline,omitempty"`
	// TraceContext is the W3C trace context the task's spans continue.
	TraceContext map[string]string `json:"traceContext,omitempty"`
	// ProgressPatchTickDuration is how often the task's progress is
	// reported and ProgressFileTickDuration how often its progress file is
	// read. Progress is monitored only when both are set.
	ProgressPatchTickDuration *metav1.Duration `json:"progressPatchTickDuration,omitempty"`
	ProgressFileTickDuration  *metav1.Duration `json:"progressFileTickDuration,omitempty"`
}

// ResultRequest is the body of a PUT to ResultPath.
type ResultRequest struct {
	// Result is the task's final result: its phase, message and outputs.
	Result wfv1.NodeResult `json:"result"`
}

// ProgressRequest is the body of a PUT to ProgressPath.
type ProgressRequest struct {
	Progress wfv1.Progress `json:"progress"`
}

// timeOf returns t's time, or the zero time if t is nil.
func timeOf(t *metav1.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.Time
}
