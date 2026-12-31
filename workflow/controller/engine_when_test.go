package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

// A task's when decides whether the task starts. The tests in this file change
// its value once the task, or some of its items, has started.

const whenTestdata = "@testdata/engine_when/"

// whenStart is r4Start for a workflow, which may already have a status, as one
// that `argo retry` or `argo resubmit --memoized` produced does.
func whenStart(t *testing.T, wf *wfv1.Workflow) (context.Context, *r4Run) {
	t.Helper()
	return r4Start(t, wfv1.MustMarshallJSON(wf))
}

func whenSucceed(n *wfv1.NodeStatus) apiv1.PodPhase {
	if n.Fulfilled() {
		return ""
	}
	return apiv1.PodSucceeded
}

// whenAgeWorkflow takes {{workflow.duration}} past the 1000 seconds that the
// manifests compare it with.
func (r *r4Run) whenAgeWorkflow(ctx context.Context) {
	r.t.Helper()
	updateStored(ctx, r.t, r.controller, r.woc.wf, func(wf *wfv1.Workflow) {
		wf.Status.StartedAt = metav1.NewTime(wf.Status.StartedAt.Add(-time.Hour))
	})
}

// whenSetResult sets the result of the finished script task named display, in
// its node and in the task result it is merged from on every reconcile.
func (r *r4Run) whenSetResult(ctx context.Context, display string, result *string) {
	r.t.Helper()
	node := r.woc.wf.Status.Nodes.FindByDisplayName(display)
	require.NotNil(r.t, node, display)
	updateStoredNode(ctx, r.t, r.controller, r.woc.wf, node.ID, func(n *wfv1.NodeStatus) {
		n.Outputs = &wfv1.Outputs{Result: result}
	})
	results := r.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(r.woc.wf.Namespace)
	stored, err := results.Get(ctx, node.ID, metav1.GetOptions{})
	require.NoError(r.t, err)
	stored.Outputs = &wfv1.Outputs{Result: result}
	stored, err = results.Update(ctx, stored, metav1.UpdateOptions{})
	require.NoError(r.t, err)
	waitForInformer(ctx, r.controller.taskResultInformer, stored, func(obj any) bool {
		return ptr.Equal(obj.(*wfv1.WorkflowTaskResult).Outputs.Result, result)
	})
}

// TestEngine_WhenFalseAfterRetryParameter: `argo retry -p` makes the when of a
// task whose nested template it re-runs false. The nested template is carried
// on with, while the leaf task, whose node retry deleted, starts afresh and is
// skipped. A step cannot get here: with -p, retry deletes the nodes of the
// steps in a group that it resets.
func TestEngine_WhenFalseAfterRetryParameter(t *testing.T) {
	for _, entrypoint := range []string{"dag-nested-dag", "dag-nested-steps"} {
		t.Run(entrypoint, func(t *testing.T) {
			wf := wfv1.MustUnmarshalWorkflow(whenTestdata + "retry-parameter.yaml")
			wf.Spec.Entrypoint = entrypoint
			ctx, r := whenStart(t, wf)
			r.drive(ctx, 5, func(*wfv1.NodeStatus) apiv1.PodPhase { return apiv1.PodFailed })
			require.Equal(t, wfv1.WorkflowFailed, r.woc.wf.Status.Phase)

			retried, _, err := wfutil.FormulateRetryWorkflow(ctx, r.woc.wf, false, "", []string{"mode=quick"})
			require.NoError(t, err)
			require.Equal(t, wfv1.NodeRunning, retried.Status.Nodes.FindByDisplayName("deploy").Phase)
			ctx, r = whenStart(t, retried)
			r.drive(ctx, 5, whenSucceed)

			assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase)
			assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("deploy"))
			assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("second"))
			assert.Equal(t, wfv1.NodeSkipped, r.r4Phase("leaf"))
		})
	}
}

// TestEngine_WhenFalseAfterMemoizedResubmit: a memoized resubmit records the
// pods that succeeded as Skipped, so a when that needs a pod's task to have
// Succeeded turns false for the nested template that is to be re-run.
func TestEngine_WhenFalseAfterMemoizedResubmit(t *testing.T) {
	ctx, r := r4Start(t, whenTestdata+"resubmit-status.yaml")
	r.drive(ctx, 5, func(n *wfv1.NodeStatus) apiv1.PodPhase {
		if n.DisplayName == "second" {
			return apiv1.PodFailed
		}
		return apiv1.PodSucceeded
	})
	require.Equal(t, wfv1.WorkflowFailed, r.woc.wf.Status.Phase)

	resubmitted, err := wfutil.FormulateResubmitWorkflow(ctx, r.woc.wf, true, nil)
	require.NoError(t, err)
	require.Equal(t, wfv1.NodeSkipped, resubmitted.Status.Nodes.FindByDisplayName("build").Phase)
	ctx, r = whenStart(t, resubmitted)
	r.drive(ctx, 5, whenSucceed)

	assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase)
	assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("deploy"))
	assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("second"))
}

// TestEngine_WhenChangedByOwnGlobalOutput: a nested template changes the
// global output that its own task's when reads, to a value that makes the when
// false or invalid.
func TestEngine_WhenChangedByOwnGlobalOutput(t *testing.T) {
	for _, entrypoint := range []string{"dag", "steps"} {
		for name, value := range map[string]string{"false": "off", "invalid": "off ("} {
			t.Run(entrypoint+"/"+name, func(t *testing.T) {
				wf := wfv1.MustUnmarshalWorkflow(whenTestdata + "global-output.yaml")
				wf.Spec.Entrypoint = entrypoint
				ctx, r := whenStart(t, wf)
				flag := func(node, value string) {
					n := r.woc.wf.Status.Nodes.FindByDisplayName(node)
					require.NotNil(t, n, node)
					r4TaskResultOutputs(ctx, r.woc, n.Name, wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "flag", GlobalName: "flag", Value: wfv1.AnyStringPtr(value)}}})
				}
				flag("set", "on")
				r.r4SetPods(ctx, map[string]apiv1.PodPhase{"set": apiv1.PodSucceeded})
				flag("reset", value)
				r.drive(ctx, 5, whenSucceed)

				assert.Equal(t, value, r.woc.wf.Status.Outputs.Parameters[0].Value.String())
				assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase)
				assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("change"))
				assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("after"))
			})
		}
	}
}

// TestEngine_WhenFalseWhileRetrying: the when of a container task turns false
// while its first attempt runs. The attempt fails and is still retried.
func TestEngine_WhenFalseWhileRetrying(t *testing.T) {
	ctx, r := r4Start(t, whenTestdata+"duration-retry-strategy.yaml")
	r.whenAgeWorkflow(ctx)
	r.r4SetPods(ctx, map[string]apiv1.PodPhase{"work(0)": apiv1.PodFailed})
	r.drive(ctx, 5, whenSucceed)

	assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase)
	assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("work"))
	assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("work(1)"))
}

// whenDropTaskGroup hangs the items of the expanded step named display off
// their StepGroup, with no TaskGroup, as a controller older than the Engine
// recorded them.
func (r *r4Run) whenDropTaskGroup(ctx context.Context, display string) {
	r.t.Helper()
	updateStored(ctx, r.t, r.controller, r.woc.wf, func(wf *wfv1.Workflow) {
		tg := wf.Status.Nodes.FindByDisplayName(display)
		require.NotNil(r.t, tg, display)
		for id, n := range wf.Status.Nodes {
			if i := slices.Index(n.Children, tg.ID); i >= 0 {
				n.Children = slices.Replace(n.Children, i, i+1, tg.Children...)
				wf.Status.Nodes[id] = n
			}
		}
		delete(wf.Status.Nodes, tg.ID)
	})
}

// TestEngine_WhenFalseWithItemsLeftToStart: the when of a fan-out turns false
// while its first item runs and the second waits for parallelism. The first
// item runs to its end, retry included; the second is skipped. The same holds
// for the items of a step that a controller older than the Engine started.
func TestEngine_WhenFalseWithItemsLeftToStart(t *testing.T) {
	for _, tt := range []struct {
		name, entrypoint, gen string
		legacy                bool
	}{
		{name: "dag", entrypoint: "dag", gen: "when-fan.gen"},
		{name: "steps", entrypoint: "steps", gen: "when-fan[0].gen"},
		{name: "steps from an older controller", entrypoint: "steps", gen: "when-fan[0].gen", legacy: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wf := wfv1.MustUnmarshalWorkflow(whenTestdata + "fan-out.yaml")
			wf.Spec.Entrypoint = tt.entrypoint
			ctx, r := whenStart(t, wf)
			r4TaskResultOutputs(ctx, r.woc, tt.gen, wfv1.Outputs{Result: new(`["a","b"]`)})
			r.r4SetPods(ctx, map[string]apiv1.PodPhase{"gen": apiv1.PodSucceeded})
			require.NotEmpty(t, r.r4Phase("fan(0:a)"))
			require.Empty(t, r.r4Phase("fan(1:b)"))

			r.whenAgeWorkflow(ctx)
			if tt.legacy {
				r.whenDropTaskGroup(ctx, "fan")
			}
			r.r4SetPods(ctx, map[string]apiv1.PodPhase{"fan(0:a)(0)": apiv1.PodFailed})
			assert.Equal(t, wfv1.NodeRunning, r.r4Phase("fan"))
			assert.Equal(t, wfv1.NodeSkipped, r.r4Phase("fan(1:b)"))
			r.drive(ctx, 5, whenSucceed)

			assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase)
			assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("fan(0:a)(1)"))
		})
	}
}

// TestEngine_WhenFalseBeforeResetItemsStart: `argo retry -p` resets a fan-out
// none of whose items is left and makes its when false. The fan-out has not
// started again, so an argument that can no longer be resolved is no error.
func TestEngine_WhenFalseBeforeResetItemsStart(t *testing.T) {
	ctx, r := r4Start(t, whenTestdata+"retry-fan-out.yaml")
	r.drive(ctx, 5, func(*wfv1.NodeStatus) apiv1.PodPhase { return apiv1.PodFailed })
	require.Equal(t, wfv1.WorkflowFailed, r.woc.wf.Status.Phase)

	retried, _, err := wfutil.FormulateRetryWorkflow(ctx, r.woc.wf, false, "", []string{"mode=quick", "count=none"})
	require.NoError(t, err)
	require.Equal(t, wfv1.NodeRunning, retried.Status.Nodes.FindByDisplayName("fan").Phase)
	require.Nil(t, retried.Status.Nodes.FindByDisplayName("fan(0:a)"))
	ctx, r = whenStart(t, retried)
	r.drive(ctx, 5, whenSucceed)

	assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase, r.woc.wf.Status.Message)
	assert.Equal(t, wfv1.NodeSkipped, r.r4Phase("fan(0:a)"))
}

// TestEngine_WhenUnresolvedWithItemsLeftToStart: the when of a fan-out can no
// longer be resolved while its first item runs and the second waits for
// parallelism. The first item runs to its end and releases its lock; the second
// waits for a missing output, and ends Error if the when's expression fails;
// its exit hook then runs, as that of a task that ends Error unstarted does.
func TestEngine_WhenUnresolvedWithItemsLeftToStart(t *testing.T) {
	// The first item finishes with its pod, or, if retried, only when it is
	// re-entered.
	start := func(t *testing.T, result *string, retried bool) (context.Context, *r4Run) {
		wf := wfv1.MustUnmarshalWorkflow(whenTestdata + "fan-out-output.yaml")
		pod := "fan(0:a)(0)"
		if !retried {
			i := slices.IndexFunc(wf.Spec.Templates, func(tmpl wfv1.Template) bool { return tmpl.Name == "flaky" })
			wf.Spec.Templates[i].RetryStrategy = nil
			pod = "fan(0:a)"
		}
		ctx, r := r4StartLocked(t, wfv1.MustMarshallJSON(wf))
		r4TaskResultOutputs(ctx, r.woc, "when-fan-output.gen", wfv1.Outputs{Result: new("1")})
		r.r4SetPods(ctx, map[string]apiv1.PodPhase{"gen": apiv1.PodSucceeded})
		require.NotEmpty(t, r.r4Phase("fan(0:a)"))
		require.Empty(t, r.r4Phase("fan(1:b)"))
		require.NotEmpty(t, lockHolders(r.woc.wf))
		r.whenSetResult(ctx, "gen", result)
		r.r4SetPods(ctx, map[string]apiv1.PodPhase{pod: apiv1.PodSucceeded})
		require.Equal(t, wfv1.NodeSucceeded, r.r4Phase("fan(0:a)"))
		assert.Empty(t, lockHolders(r.woc.wf))
		return ctx, r
	}
	t.Run("missing", func(t *testing.T) {
		ctx, r := start(t, nil, false)
		assert.Empty(t, r.r4Phase("fan(1:b)"))
		assert.Equal(t, wfv1.NodeRunning, r.r4Phase("fan"))

		r.whenSetResult(ctx, "gen", new("1"))
		r.op(ctx)
		r.drive(ctx, 5, whenSucceed)
		assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase)
		assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("fan(1:b)"))
	})
	t.Run("error", func(t *testing.T) {
		ctx, r := start(t, new("x"), true)
		assert.Equal(t, wfv1.NodeError, r.r4Phase("fan(1:b)"))

		r.drive(ctx, 5, whenSucceed)
		assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("fan(0:a).onExit"))
		assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("fan(1:b).onExit"))
		assert.Equal(t, wfv1.NodeError, r.r4Phase("fan"))
		assert.Equal(t, wfv1.WorkflowError, r.woc.wf.Status.Phase)
	})
}

// TestEngine_WhenFalseWithUnresolvedArgument: the argument of a fan-out can no
// longer be resolved while its first item runs and the second waits for
// parallelism. If the when is false and the first item finishes, the second is
// skipped, and the first keeps its outcome and its exit hook; the list of items
// must still resolve. No pod starts with an unresolved argument: the fan-out
// ends Error if the first item is to be retried, and the second item waits for a
// missing output if the when is still true.
func TestEngine_WhenFalseWithUnresolvedArgument(t *testing.T) {
	for entrypoint, prefix := range map[string][2]string{"dag": {".", "."}, "steps": {"[0].", "[1]."}} {
		start := func(t *testing.T, retry *wfv1.RetryStrategy) (context.Context, *r4Run) {
			wf := wfv1.MustUnmarshalWorkflow(whenTestdata + "fan-out-argument.yaml")
			wf.Spec.Entrypoint = entrypoint
			i := slices.IndexFunc(wf.Spec.Templates, func(tmpl wfv1.Template) bool { return tmpl.Name == "work" })
			wf.Spec.Templates[i].RetryStrategy = retry
			ctx, r := whenStart(t, wf)
			r4TaskResultOutputs(ctx, r.woc, wf.Name+prefix[0]+"list", wfv1.Outputs{Result: new(`["a","b"]`)})
			r.r4SetPods(ctx, map[string]apiv1.PodPhase{"list": apiv1.PodSucceeded})
			r4TaskResultOutputs(ctx, r.woc, wf.Name+prefix[1]+"gen", wfv1.Outputs{Result: new("1")})
			r.r4SetPods(ctx, map[string]apiv1.PodPhase{"gen": apiv1.PodSucceeded})
			require.NotEmpty(t, r.r4Phase("fan(0:a)"))
			require.Empty(t, r.r4Phase("fan(1:b)"))
			return ctx, r
		}
		for _, tt := range []struct {
			name        string
			pod         apiv1.PodPhase
			item        wfv1.NodePhase
			wf          wfv1.WorkflowPhase
			missingList bool
		}{
			{name: "succeeded", pod: apiv1.PodSucceeded, item: wfv1.NodeSucceeded, wf: wfv1.WorkflowSucceeded},
			{name: "failed", pod: apiv1.PodFailed, item: wfv1.NodeFailed, wf: wfv1.WorkflowFailed},
			{name: "missing list", pod: apiv1.PodSucceeded, item: wfv1.NodeSucceeded, wf: wfv1.WorkflowSucceeded, missingList: true},
		} {
			t.Run(entrypoint+"/"+tt.name, func(t *testing.T) {
				ctx, r := start(t, nil)
				r.whenAgeWorkflow(ctx)
				r.whenSetResult(ctx, "gen", new("none"))
				if tt.missingList {
					r.whenSetResult(ctx, "list", nil)
				}
				r.r4SetPods(ctx, map[string]apiv1.PodPhase{"fan(0:a)": tt.pod})
				if tt.missingList {
					assert.Empty(t, r.r4Phase("fan(1:b)"))
					assert.Equal(t, wfv1.NodeRunning, r.r4Phase("fan"))
					pods, err := listPods(ctx, r.woc)
					require.NoError(t, err)
					assert.Len(t, pods.Items, 3, "list, gen and the first item")
					r.whenSetResult(ctx, "list", new(`["a","b"]`))
					r.op(ctx)
				}
				r.drive(ctx, 5, whenSucceed)
				assert.Equal(t, tt.item, r.r4Phase("fan(0:a)"))
				assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("fan(0:a).onExit"))
				assert.Equal(t, wfv1.NodeSkipped, r.r4Phase("fan(1:b)"))
				assert.Equal(t, tt.item, r.r4Phase("fan"))
				assert.Equal(t, tt.wf, r.woc.wf.Status.Phase)
			})
		}
		for _, legacy := range []bool{false, true} {
			name := entrypoint + "/to be retried"
			if legacy {
				if entrypoint == "dag" {
					continue
				}
				name += ", from an older controller"
			}
			t.Run(name, func(t *testing.T) {
				ctx, r := start(t, &wfv1.RetryStrategy{Limit: new(intstr.FromInt32(2))})
				r.whenAgeWorkflow(ctx)
				r.whenSetResult(ctx, "gen", new("none"))
				if legacy {
					r.whenDropTaskGroup(ctx, "fan")
				}
				r.r4SetPods(ctx, map[string]apiv1.PodPhase{"fan(0:a)(0)": apiv1.PodFailed})
				assert.Empty(t, r.r4Phase("fan(0:a)(1)"))
				assert.Equal(t, wfv1.NodeError, r.r4Phase("fan"))
			})
		}
		t.Run(entrypoint+"/when still true", func(t *testing.T) {
			ctx, r := start(t, nil)
			r.whenSetResult(ctx, "gen", nil)
			r.r4SetPods(ctx, map[string]apiv1.PodPhase{"fan(0:a)": apiv1.PodSucceeded})
			assert.Empty(t, r.r4Phase("fan(1:b)"))
			assert.Equal(t, wfv1.NodeRunning, r.r4Phase("fan"))

			r.whenSetResult(ctx, "gen", new("1"))
			r.op(ctx)
			r.drive(ctx, 5, whenSucceed)
			assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase)
			assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("fan(1:b)"))
		})
	}
}

// TestEngine_WhenFalseWhileHoldingOrAwaitingLock: the when of two tasks turns
// false while one holds a mutex and the other, which has a node, waits for it.
// The holder's lock is released when it finishes, and the waiter then runs.
func TestEngine_WhenFalseWhileHoldingOrAwaitingLock(t *testing.T) {
	ctx, r := r4StartLocked(t, whenTestdata+"mutex.yaml")
	r4TaskResultOutputs(ctx, r.woc, "when-mutex.gen", wfv1.Outputs{Result: new("key")})
	r.r4SetPods(ctx, map[string]apiv1.PodPhase{"gen": apiv1.PodSucceeded})
	second := r.woc.wf.Status.Nodes.FindByDisplayName("second")
	require.NotNil(t, second)
	require.NotNil(t, second.SynchronizationStatus)
	require.NotEmpty(t, second.SynchronizationStatus.Waiting)

	r.whenAgeWorkflow(ctx)
	r.r4SetPods(ctx, map[string]apiv1.PodPhase{"first": apiv1.PodSucceeded})
	second = r.woc.wf.Status.Nodes.FindByDisplayName("second")
	assert.Equal(t, map[string]bool{second.ID: true}, lockHolders(r.woc.wf))
	assert.Equal(t, "key", second.Inputs.Parameters[0].Value.String())

	r.r4SetPods(ctx, map[string]apiv1.PodPhase{"second": apiv1.PodSucceeded})
	assert.Equal(t, wfv1.NodeSucceeded, r.r4Phase("second"))
	assert.Equal(t, wfv1.NodeRunning, r.r4Phase("other"))
	assert.Empty(t, lockHolders(r.woc.wf))
}
