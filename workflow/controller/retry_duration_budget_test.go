package controller

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	intstrutil "github.com/argoproj/argo-workflows/v4/util/intstr"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
)

// retryFixture builds a retry node with `children` failed children, and returns
// the parent node plus the child ids, ready for processNodeRetries.
func retryFixture(t *testing.T, children int) (*wfOperationCtx, *wfv1.NodeStatus, []string) {
	t.Helper()
	cancel, controller := newController(logging.TestContext(t.Context()))
	t.Cleanup(cancel)
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	ctx := logging.TestContext(t.Context())
	woc := newWorkflowOperationCtx(ctx, wf, controller)

	nodeName := "test-node"
	nodeID := woc.wf.NodeID(nodeName)
	ctx, node := woc.initializeNode(ctx, nodeName, wfv1.NodeTypeRetry, "", &wfv1.WorkflowStep{}, "", wfv1.NodeRunning, &wfv1.NodeFlag{}, true)
	woc.wf.Status.Nodes[nodeID] = *node

	var childIDs []string
	for i := range children {
		childName := fmt.Sprintf("%s(%d)", nodeName, i)
		_, child := woc.initializeNode(ctx, childName, wfv1.NodeTypePod, "", &wfv1.WorkflowStep{}, "", wfv1.NodeRunning, &wfv1.NodeFlag{Retried: true}, true)
		woc.addChildNode(ctx, nodeName, childName)
		woc.markNodePhase(ctx, childName, wfv1.NodeFailed)
		childIDs = append(childIDs, child.ID)
	}
	n, err := woc.wf.GetNodeByName(nodeName)
	require.NoError(t, err)
	return woc, n, childIDs
}

// A retry the limit would have rejected anyway must not be attributed to the duration
// budget. This is the requirement from #16856 that the counter report the reason the
// retry did not happen rather than whichever check the controller evaluated first.
func TestRetryStop_LimitExhausted(t *testing.T) {
	woc, node, childIDs := retryFixture(t, 4)
	lastChild, err := woc.wf.Status.Nodes.Get(childIDs[len(childIDs)-1])
	require.NoError(t, err)

	strategy := wfv1.RetryStrategy{Limit: intstrutil.ParsePtr("2"), RetryPolicy: wfv1.RetryPolicyOnFailure}
	verdict, err := woc.retryStop(logging.TestContext(t.Context()), node, lastChild, childIDs, strategy)
	require.NoError(t, err)
	assert.True(t, verdict.stop, "limit is already exhausted")
	assert.Equal(t, "No more retries left", verdict.message)
}

func TestRetryStop_NothingStopsIt(t *testing.T) {
	woc, node, childIDs := retryFixture(t, 1)
	lastChild, err := woc.wf.Status.Nodes.Get(childIDs[len(childIDs)-1])
	require.NoError(t, err)

	strategy := wfv1.RetryStrategy{Limit: intstrutil.ParsePtr("5"), RetryPolicy: wfv1.RetryPolicyOnFailure}
	verdict, err := woc.retryStop(logging.TestContext(t.Context()), node, lastChild, childIDs, strategy)
	require.NoError(t, err)
	assert.False(t, verdict.stop)
}

// TestRetryStrategyTerminatedCounted drives the two backoff.maxDuration branches of
// processNodeRetries and checks the counter goes up only when nothing but the
// duration budget stopped the retry.
func TestRetryStrategyTerminatedCounted(t *testing.T) {
	for _, branch := range []struct {
		name   string
		reason metrics.RetryTerminationReason
		// backoff and how long ago the first attempt started
		backoff   wfv1.Backoff
		startedAt time.Duration
	}{
		{"MaxDurationExceeded", metrics.RetryTerminationMaxDurationExceeded,
			wfv1.Backoff{Duration: "1s", MaxDuration: "1m"}, time.Hour},
		{"BackoffWouldExceedMaxDuration", metrics.RetryTerminationBackoffWouldExceedMaxDuration,
			wfv1.Backoff{Duration: "2h", MaxDuration: "1h"}, 0},
	} {
		for _, tc := range []struct {
			name     string
			children int
			strategy wfv1.RetryStrategy
			want     int64
		}{
			{"only the budget stops it", 1, wfv1.RetryStrategy{Limit: intstrutil.ParsePtr("5"), RetryPolicy: wfv1.RetryPolicyOnFailure}, 1},
			{"limit exhausted", 4, wfv1.RetryStrategy{Limit: intstrutil.ParsePtr("2"), RetryPolicy: wfv1.RetryPolicyOnFailure}, 0},
			{"policy refuses", 1, wfv1.RetryStrategy{Limit: intstrutil.ParsePtr("5"), RetryPolicy: wfv1.RetryPolicyOnError}, 0},
			{"expression refuses", 1, wfv1.RetryStrategy{Limit: intstrutil.ParsePtr("5"), RetryPolicy: wfv1.RetryPolicyOnFailure, Expression: "false"}, 0},
		} {
			t.Run(branch.name+"/"+tc.name, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				woc, node, childIDs := retryFixture(t, tc.children)
				now := time.Now()
				for i, id := range childIDs {
					child, err := woc.wf.Status.Nodes.Get(id)
					require.NoError(t, err)
					if i == 0 {
						child.StartedAt = metav1.NewTime(now.Add(-branch.startedAt))
					}
					child.FinishedAt = metav1.NewTime(now)
					woc.wf.Status.Nodes.Set(ctx, id, *child)
				}
				backoff := branch.backoff
				tc.strategy.Backoff = &backoff

				got, _, err := woc.processNodeRetries(ctx, node, tc.strategy, &executeTemplateOpts{})
				require.NoError(t, err)
				assert.Equal(t, wfv1.NodeFailed, got.Phase, "the duration budget fails the node either way")

				attribs := attribute.NewSet(
					attribute.String(telemetry.AttribRetryTerminationReason, string(branch.reason)),
					attribute.String(telemetry.AttribWorkflowNamespace, woc.wf.Namespace),
				)
				count, err := testExporter.GetInt64CounterValue(ctx, telemetry.InstrumentRetryStrategyTerminationsTotal.Name(), &attribs)
				if tc.want == 0 {
					// Nothing was ever recorded under this reason, so there is no data point.
					assert.Error(t, err)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.want, count)
			})
		}
	}
}

// TestRetryDurationStopLogsOneReason checks that when the duration budget and
// the limit have both run out, the controller logs only the duration reason,
// which is the one the node's message gives, and that with no budget it logs
// the limit's. The duration branches ask
// retryStop whether it would have stopped the retry anyway, and that question
// must not log an answer of its own.
func TestRetryDurationStopLogsOneReason(t *testing.T) {
	reasons := []string{
		"Max duration limit exceeded. Failing...",
		"Backoff would exceed max duration limit. Failing...",
		"No more retries left. Failing...",
		"Node not set to be retried",
		"retryStrategy.expression evaluated to false. Failing...",
	}
	for _, branch := range []struct {
		name      string
		backoff   *wfv1.Backoff
		startedAt time.Duration
		want      string
	}{
		{"MaxDurationExceeded", &wfv1.Backoff{Duration: "1s", MaxDuration: "1m"}, time.Hour, "Max duration limit exceeded. Failing..."},
		{"BackoffWouldExceedMaxDuration", &wfv1.Backoff{Duration: "2h", MaxDuration: "1h"}, 0, "Backoff would exceed max duration limit. Failing..."},
		// With no budget, the limit is the reason, and processNodeRetries logs it.
		{"NoBudget", nil, 0, "No more retries left. Failing..."},
	} {
		t.Run(branch.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			woc, node, childIDs := retryFixture(t, 4)
			hook := logging.NewTestHook()
			woc.log = logging.NewTestLogger(logging.Info, logging.Text, hook)
			now := time.Now()
			for i, id := range childIDs {
				child, err := woc.wf.Status.Nodes.Get(id)
				require.NoError(t, err)
				if i == 0 {
					child.StartedAt = metav1.NewTime(now.Add(-branch.startedAt))
				}
				child.FinishedAt = metav1.NewTime(now)
				woc.wf.Status.Nodes.Set(ctx, id, *child)
			}
			strategy := wfv1.RetryStrategy{Limit: intstrutil.ParsePtr("2"), RetryPolicy: wfv1.RetryPolicyOnFailure, Backoff: branch.backoff}

			_, _, err := woc.processNodeRetries(ctx, node, strategy, &executeTemplateOpts{})
			require.NoError(t, err)

			var logged []string
			for _, e := range hook.AllEntries() {
				if slices.Contains(reasons, e.Msg) {
					logged = append(logged, e.Msg)
				}
			}
			assert.Equal(t, []string{branch.want}, logged)
		})
	}
}
