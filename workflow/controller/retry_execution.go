package controller

import (
	"slices"
	"time"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// A Pod-only default must not turn a Steps, DAG or pooled task into an
// unlimited retry loop. Keep any other applicable retry controls.
func withoutExecutionBudget(rs *wfv1.RetryStrategy) *wfv1.RetryStrategy {
	if rs.Limit == nil && rs.RetryPolicy == "" && rs.Backoff == nil && rs.Expression == "" {
		return nil
	}
	filtered := *rs
	filtered.MaxExecutionDuration = nil
	return &filtered
}

// observeExecution records one interval across the main containers. Capture
// its end even while the Pod is still running the wait container.
func observeExecution(node *wfv1.NodeStatus, pod *apiv1.Pod, now time.Time) bool {
	start, duration := node.ExecutionStartedAt, node.ExecutionDuration
	observeStart := func(t metav1.Time) {
		if t.Unix() > 0 && (start == nil || t.Before(start)) {
			start = &t
		}
	}
	// assessNodeStatus treats unexpected phases, including Unknown, as errors.
	phase := pod.Status.Phase
	terminal := phase != "" && phase != apiv1.PodPending && phase != apiv1.PodRunning
	// A partial update can omit the member that finished last.
	var finish time.Time
	if start != nil && duration != "" {
		if elapsed, err := time.ParseDuration(duration); err == nil {
			finish = start.Add(elapsed)
		}
	}
	unfinished := false
	for _, c := range pod.Status.ContainerStatuses {
		if !slices.Contains(node.ExecutionContainerNames, c.Name) {
			continue
		}
		term := c.State.Terminated
		if previous := c.LastTerminationState.Terminated; previous != nil {
			observeStart(previous.StartedAt)
			if c.State.Waiting != nil {
				// The restart wait counts only if the container runs again.
				term = previous
			}
		}
		if running := c.State.Running; running != nil {
			observeStart(running.StartedAt)
			unfinished = true
		}
		if term != nil {
			observeStart(term.StartedAt)
			if term.FinishedAt.Unix() <= 0 {
				unfinished = true
			} else if term.FinishedAt.After(finish) {
				finish = term.FinishedAt.Time
			}
		}
	}
	if start == nil {
		return false
	}
	duration = ""
	if !unfinished && !finish.Before(start.Time) {
		duration = finish.Sub(start.Time).String()
	} else if terminal {
		duration = max(0, now.Sub(start.Time)).String()
	}
	if terminal {
		node.ExecutionContainerNames = nil
	} else if start == node.ExecutionStartedAt && duration == node.ExecutionDuration {
		return false
	}
	node.ExecutionStartedAt, node.ExecutionDuration = start, duration
	return true
}

// Subtract completed attempts from the budget so replaying a reconciliation
// cannot charge an attempt twice.
func executionBudgetExhausted(value string, ids []string, nodes wfv1.Nodes) (bool, error) {
	remaining, err := common.ParseMaxExecutionDuration(value)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		attempt := nodes[id]
		if !attempt.FailedOrError() || attempt.ExecutionDuration == "" {
			continue
		}
		elapsed, parseErr := time.ParseDuration(attempt.ExecutionDuration)
		if parseErr != nil {
			return false, parseErr
		}
		remaining -= elapsed
		if remaining <= 0 {
			return true, nil
		}
	}
	return false, nil
}
