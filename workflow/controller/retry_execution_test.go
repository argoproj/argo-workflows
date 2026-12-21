package controller

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func executionInterval(name string, from, to time.Time) apiv1.ContainerStatus {
	return apiv1.ContainerStatus{Name: name, State: apiv1.ContainerState{Terminated: &apiv1.ContainerStateTerminated{
		StartedAt: metav1.NewTime(from), FinishedAt: metav1.NewTime(to), ExitCode: 1,
	}}}
}

func TestRetryExecutionDuration(t *testing.T) {
	for _, scope := range []string{"template", "workflow", "defaults", "omitted"} {
		t.Run(scope, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
			wf.Spec.Arguments.Parameters = []wfv1.Parameter{{Name: "budget", Value: wfv1.AnyStringPtr("5s")}}
			rs := &wfv1.RetryStrategy{Limit: new(intstr.FromInt32(3)), RetryPolicy: wfv1.RetryPolicyAlways, MaxExecutionDuration: new("{{workflow.parameters.budget}}")}
			switch scope {
			case "workflow":
				wf.Spec.RetryStrategy = rs
			case "defaults":
				wf.Spec.TemplateDefaults = &wfv1.Template{RetryStrategy: rs}
			case "omitted":
				rs.MaxExecutionDuration = nil
				fallthrough
			default:
				wf.Spec.Templates[0].RetryStrategy = rs
			}
			cancel, controller := newController(ctx, wf)
			defer cancel()
			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)
			fail := func(elapsed time.Duration) {
				makePodsPhase(ctx, woc, apiv1.PodFailed, func(p *apiv1.Pod, woc *wfOperationCtx) {
					end := time.Now().Truncate(time.Second)
					p.Status.ContainerStatuses = []apiv1.ContainerStatus{executionInterval("main", end.Add(-elapsed), end)}
					woc.wf.Status.MarkTaskResultComplete(ctx, woc.nodeID(p))
				})
				woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
				woc.operate(ctx)
			}
			fail(3 * time.Second)
			require.Len(t, woc.wf.Status.Nodes[wf.Name].Children, 2)
			woc.wf.Spec.Arguments.Parameters[0].Value = wfv1.AnyStringPtr("1h")
			fail(2 * time.Second)
			parent := woc.wf.Status.Nodes[wf.Name]
			if scope == "omitted" {
				require.Len(t, parent.Children, 3)
				require.Nil(t, woc.wf.Status.Nodes[parent.Children[0]].ExecutionStartedAt)
				return
			}
			// Manual retries and resubmissions still need the original expression.
			require.Equal(t, wf.Spec.RetryStrategy, woc.wf.Spec.RetryStrategy)
			require.Equal(t, wf.Spec.TemplateDefaults, woc.wf.Spec.TemplateDefaults)
			require.Equal(t, "5s", parent.RetryMaxExecutionDuration)
			require.Len(t, parent.Children, 2)
			require.Equal(t, wfv1.NodeFailed, parent.Phase)
			require.Contains(t, parent.Message, "Max execution duration")
		})
	}
}

func TestRetryExecutionAcceptsSuccessOverBudget(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	wf.Spec.Templates[0].RetryStrategy = &wfv1.RetryStrategy{MaxExecutionDuration: new("1s")}
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded, func(p *apiv1.Pod, _ *wfOperationCtx) {
		end := time.Now().Truncate(time.Second)
		main := executionInterval("main", end.Add(-time.Minute), end)
		main.State.Terminated.ExitCode = 0
		p.Status.ContainerStatuses = []apiv1.ContainerStatus{main}
	})
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	require.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
}

func TestRetryExecutionUnknownPod(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	wf.Spec.Templates[0].RetryStrategy = &wfv1.RetryStrategy{RetryPolicy: wfv1.RetryPolicyAlways, MaxExecutionDuration: new("30s")}
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := r4Operate(t, ctx, controller, wf)
	makePodsPhase(ctx, woc, apiv1.PodRunning, func(p *apiv1.Pod, _ *wfOperationCtx) {
		p.Status.ContainerStatuses = []apiv1.ContainerStatus{{Name: "main", State: apiv1.ContainerState{
			Running: &apiv1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now().Add(-time.Minute))},
		}}}
	})
	woc = r4Operate(t, ctx, controller, wf)
	makePodsPhase(ctx, woc, apiv1.PodUnknown, func(p *apiv1.Pod, _ *wfOperationCtx) { //nolint:staticcheck // The controller still handles Unknown as an error.
		p.Status.ContainerStatuses = nil
	})
	woc = r4Operate(t, ctx, controller, wf)
	parent := woc.wf.Status.Nodes[wf.Name]
	require.Len(t, parent.Children, 1)
	require.Equal(t, wfv1.NodeError, parent.Phase)
	require.Contains(t, parent.Message, "Max execution duration")
}

func TestRetryExecutionInheritance(t *testing.T) {
	rs := &wfv1.RetryStrategy{MaxExecutionDuration: new("1m")}
	woc := &wfOperationCtx{execWf: &wfv1.Workflow{Spec: wfv1.WorkflowSpec{RetryStrategy: rs}}}
	steps := &wfv1.Template{Steps: []wfv1.ParallelSteps{{}}}
	require.Nil(t, woc.retryStrategy(steps))
	rs.Limit = new(intstr.FromInt32(2))
	woc.execWf.Spec.TemplateDefaults = &wfv1.Template{RetryStrategy: rs}
	require.NoError(t, woc.mergedTemplateDefaultsInto(steps))
	require.Nil(t, steps.RetryStrategy.MaxExecutionDuration)
	require.Equal(t, rs.Limit, steps.RetryStrategy.Limit)
	require.NotNil(t, rs.MaxExecutionDuration)
}

func TestRetryExecutionBeforeDispatch(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	wf.Spec.Arguments.Parameters = []wfv1.Parameter{{Name: "budget", Value: wfv1.AnyStringPtr("0s")}}
	wf.Spec.Templates[0].RetryStrategy = &wfv1.RetryStrategy{MaxExecutionDuration: new("{{workflow.parameters.budget}}")}
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	require.NotContains(t, woc.wf.Status.Nodes, wf.NodeID(wf.Name+"(0)"))
	require.True(t, woc.wf.Status.Phase.Completed())
}

func TestRetryExecutionAfterQuotaRejection(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(wfContainerSetParameterizedNameRejected)
	wf.Spec.Entrypoint = "run"
	tmpl := &wf.Spec.Templates[1]
	tmpl.ContainerSet.Containers[0].Name = "{{=workflow.status == 'Running' ? 'other' : 'main'}}"
	tmpl.RetryStrategy = &wfv1.RetryStrategy{Limit: new(intstr.FromInt32(2)), RetryPolicy: wfv1.RetryPolicyAlways, MaxExecutionDuration: new("5s")}
	cancel, controller := newController(ctx, wf)
	defer cancel()
	r4RejectPodCreate(controller, func(p *apiv1.Pod) bool { return findMainContainer(p) != nil },
		apierr.NewForbidden(apiv1.Resource("pods"), "test", errors.New("exceeded quota")))

	woc := r4Operate(t, ctx, controller, wf)
	id := wf.NodeID(wf.Name + "(0)")
	require.Contains(t, woc.wf.Status.Nodes[id].Message, "exceeded quota")
	require.Empty(t, woc.wf.Status.Nodes[id].ExecutionContainerNames)
	woc = r4Operate(t, ctx, controller, wf)
	require.Equal(t, []string{"other"}, woc.wf.Status.Nodes[id].ExecutionContainerNames)
	makePodsPhase(ctx, woc, apiv1.PodFailed, func(p *apiv1.Pod, _ *wfOperationCtx) {
		end := time.Now().Truncate(time.Second)
		p.Status.ContainerStatuses = []apiv1.ContainerStatus{executionInterval("other", end.Add(-9*time.Second), end)}
	})
	woc = r4Operate(t, ctx, controller, wf)
	require.Equal(t, "9s", woc.wf.Status.Nodes[id].ExecutionDuration)
	require.Len(t, woc.wf.Status.Nodes[wf.Name].Children, 1)
	require.Contains(t, woc.wf.Status.Nodes[wf.Name].Message, "Max execution duration")
}

func TestRetryExecutionLostPod(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	tmpl := &wf.Spec.Templates[0]
	node := wfv1.NodeStatus{
		ID: wf.Name, Name: wf.Name, TemplateName: tmpl.Name, Type: wfv1.NodeTypePod, Phase: wfv1.NodeRunning,
		ExecutionStartedAt: new(metav1.NewTime(time.Now().Add(-time.Minute))), TaskResultSynced: new(false),
	}
	woc.wf.Status.Nodes.Set(ctx, node.ID, node)
	pod, err := woc.createWorkflowPod(ctx, node.Name, []apiv1.Container{*tmpl.Container}, tmpl, &createWorkflowPodOpts{})
	require.NoError(t, err)
	require.Nil(t, pod, "a measured attempt must not be recreated")

	controller.Config.FailedPodRestart = &config.FailedPodRestartConfig{Enabled: true}
	evicted := &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}, Status: apiv1.PodStatus{Phase: apiv1.PodFailed, Reason: "Evicted"}}
	require.True(t, woc.assessNodeStatus(ctx, evicted, &node).FailedOrError())

	lost := woc.markNodePhase(ctx, node.Name, wfv1.NodeError, "pod deleted")
	require.True(t, lost.FinishedAt.IsZero())
	woc.wf.Status.MarkTaskResultComplete(ctx, node.ID)
	exhausted, err := executionBudgetExhausted("30s", []string{node.ID}, woc.wf.Status.Nodes)
	require.NoError(t, err)
	require.True(t, exhausted)
}

func TestRetryExecutionRestartWait(t *testing.T) {
	start := time.Now().Truncate(time.Second)
	now := start.Add(time.Minute)
	node := &wfv1.NodeStatus{ExecutionContainerNames: []string{"main"}}
	pod := &apiv1.Pod{Status: apiv1.PodStatus{Phase: apiv1.PodRunning, ContainerStatuses: []apiv1.ContainerStatus{{
		Name: "main", LastTerminationState: executionInterval("main", start, start.Add(2*time.Second)).State,
		State: apiv1.ContainerState{Waiting: &apiv1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
	}}}}
	require.True(t, observeExecution(node, pod, now))
	require.Equal(t, "2s", node.ExecutionDuration, "deletion during the restart wait")
	evicted := node.DeepCopy()
	pod.Status.Phase = apiv1.PodFailed
	require.True(t, observeExecution(evicted, pod, now))
	require.Equal(t, "2s", evicted.ExecutionDuration)
	pod.Status.Phase = apiv1.PodRunning
	pod.Status.ContainerStatuses[0].State = apiv1.ContainerState{Running: &apiv1.ContainerStateRunning{StartedAt: metav1.NewTime(now)}}
	require.True(t, observeExecution(node, pod, now))
	require.Empty(t, node.ExecutionDuration)
}

func TestRetryExecutionEnvelope(t *testing.T) {
	start := time.Now().Truncate(time.Second)
	now := start.Add(time.Minute)
	node := &wfv1.NodeStatus{ExecutionContainerNames: []string{"one", "two", "three"}}
	pod := &apiv1.Pod{Status: apiv1.PodStatus{Phase: apiv1.PodRunning, ContainerStatuses: []apiv1.ContainerStatus{
		executionInterval("sidecar", start.Add(-time.Minute), now),
		executionInterval("one", start, start.Add(4*time.Second)),
		executionInterval("two", start.Add(time.Second), start.Add(3*time.Second)),
		executionInterval("three", start.Add(6*time.Second), start.Add(8*time.Second)),
	}}}
	require.True(t, observeExecution(node, pod, now))
	require.Equal(t, "8s", node.ExecutionDuration)
	require.False(t, observeExecution(node, pod, now))
	// The wait container finished later and the final status lost timestamps.
	pod.Status.ContainerStatuses = nil
	pod.Status.Phase = apiv1.PodFailed
	require.True(t, observeExecution(node, pod, now))
	require.Equal(t, "8s", node.ExecutionDuration)

	node = &wfv1.NodeStatus{ExecutionContainerNames: []string{"one", "two"}}
	pod.Status.Phase = apiv1.PodPending
	pod.Status.ContainerStatuses = []apiv1.ContainerStatus{
		executionInterval("one", start, start.Add(2*time.Second)),
		{Name: "two", State: apiv1.ContainerState{Waiting: &apiv1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}},
	}
	require.True(t, observeExecution(node, pod, now))
	require.Equal(t, "2s", node.ExecutionDuration, "keep the known finish if the Pending Pod disappears")

	// The next update can omit the first member and skip the second's Running state.
	partial := node.DeepCopy()
	late := executionInterval("two", start.Add(5*time.Second), start.Add(9*time.Second))
	pod.Status.ContainerStatuses = []apiv1.ContainerStatus{late}
	require.True(t, observeExecution(partial, pod, now))
	require.Equal(t, "9s", partial.ExecutionDuration)
	pod.Status.Phase = apiv1.PodFailed
	pod.Status.ContainerStatuses = []apiv1.ContainerStatus{executionInterval("one", start, start.Add(2*time.Second))}
	require.True(t, observeExecution(partial, pod, now))
	require.Equal(t, "9s", partial.ExecutionDuration)

	// A later start reopens the interval, including the gap between containers.
	pod.Status.Phase = apiv1.PodRunning
	pod.Status.ContainerStatuses = []apiv1.ContainerStatus{{Name: "two", State: apiv1.ContainerState{
		Running: &apiv1.ContainerStateRunning{StartedAt: metav1.NewTime(start.Add(5 * time.Second))},
	}}}
	require.True(t, observeExecution(node, pod, now))
	require.Empty(t, node.ExecutionDuration)
	pod.Status.Phase = apiv1.PodFailed
	pod.Status.ContainerStatuses[0] = late
	require.True(t, observeExecution(node, pod, now))
	require.Equal(t, "9s", node.ExecutionDuration)

	// Subsecond timestamps can coincide after the Kubernetes API round trip.
	raw, err := json.Marshal([]apiv1.ContainerStatus{executionInterval("main", start, start.Add(time.Millisecond))})
	require.NoError(t, err)
	pod.Status.ContainerStatuses = nil
	require.NoError(t, json.Unmarshal(raw, &pod.Status.ContainerStatuses))
	node = &wfv1.NodeStatus{ExecutionContainerNames: []string{"main"}}
	require.True(t, observeExecution(node, pod, now))
	require.Equal(t, "0s", node.ExecutionDuration)

	pod.Status.ContainerStatuses = nil
	node = &wfv1.NodeStatus{ExecutionContainerNames: []string{"main"}}
	require.False(t, observeExecution(node, pod, now), "failed before starting")
	pod.Status.Phase = apiv1.PodRunning
	pod.Status.ContainerStatuses = []apiv1.ContainerStatus{{Name: "main", State: apiv1.ContainerState{
		Running: &apiv1.ContainerStateRunning{StartedAt: metav1.NewTime(start)},
	}}}
	require.True(t, observeExecution(node, pod, now))
	require.Empty(t, node.ExecutionDuration)
	pod.Status.Phase = apiv1.PodFailed
	pod.Status.ContainerStatuses = nil
	require.True(t, observeExecution(node, pod, now))
	require.Equal(t, "1m0s", node.ExecutionDuration)
}
