package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestBasicMetric(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wfcset := controller.wfclientset.ArgoprojV1alpha1().Workflows("")
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/basic-metric.yaml")
	_, err := wfcset.Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// Schedule first pod and mark completed
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)

	// Process first metrics
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	metricName := wf.Spec.Templates[0].Metrics.Prometheus[0].Name
	assert.True(t, controller.metrics.CustomMetricExists(metricName))
	attribs := attribute.NewSet(attribute.String("name", "random-int"))
	_, err = testExporter.GetFloat64GaugeValue(ctx, metricName, &attribs)
	require.NoError(t, err)
}

func TestGaugeMetric(t *testing.T) {
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/gauge-metric.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	// Schedule first pod and mark completed
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	makePodsPhase(ctx, woc, apiv1.PodFailed)

	// Process first metrics
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	attribs := attribute.NewSet(attribute.String("name", "random-int"))

	valAdd, err := testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Templates[0].Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InEpsilon(t, float64(10.0), valAdd, 0.001)

	valSub, err := testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Templates[0].Metrics.Prometheus[1].Name, &attribs)
	require.NoError(t, err)
	assert.InEpsilon(t, float64(-5.0), valSub, 0.001)

	valSet, err := testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Templates[0].Metrics.Prometheus[2].Name, &attribs)
	require.NoError(t, err)
	assert.InEpsilon(t, float64(50.0), valSet, 0.001)

	valDefault, err := testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Templates[0].Metrics.Prometheus[3].Name, &attribs)
	require.NoError(t, err)
	assert.InEpsilon(t, float64(15.0), valDefault, 0.001)
}

func TestCounterMetric(t *testing.T) {
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/counter-metric.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	// Schedule first pod and mark completed
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	makePodsPhase(ctx, woc, apiv1.PodFailed)

	// Process first metrics
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	attribs := attribute.NewSet(attribute.String("name", "flakey"))

	valTotal, err := testExporter.GetFloat64CounterValue(ctx, woc.wf.Spec.Templates[0].Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InDelta(t, float64(1), valTotal, 0.001)

	valError, err := testExporter.GetFloat64CounterValue(ctx, woc.wf.Spec.Templates[0].Metrics.Prometheus[1].Name, &attribs)
	require.NoError(t, err)
	assert.InDelta(t, float64(1), valError, 0.001)
}

func TestMetricEmissionSameOperationCreationAndFailure(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wfcset := controller.wfclientset.ArgoprojV1alpha1().Workflows("")
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/metric-emission-same-operation-creation-and-failure.yaml")
	_, err := wfcset.Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)

	woc.operate(ctx)

	attribs := attribute.NewSet()

	valError, err := testExporter.GetFloat64CounterValue(ctx, woc.wf.Spec.Templates[1].Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InDelta(t, float64(1), valError, 0.001)
}

func TestRetryStrategyMetric(t *testing.T) {
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/retry-strategy-metric.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// Ensure no metrics have been emitted yet
	metricErrorDesc := wf.Spec.Templates[0].Metrics.Prometheus[0].GetKey()
	assert.Nil(t, controller.metrics.GetCustomMetric(metricErrorDesc))
	metricErrorDesc = wf.Spec.Templates[1].Metrics.Prometheus[0].GetKey()
	assert.Nil(t, controller.metrics.GetCustomMetric(metricErrorDesc))

	// Simulate pod succeeded
	podNode := woc.wf.Status.Nodes["workflow-template-whalesay-9pk8f-1966833540"]
	podNode.Phase = v1alpha1.NodeSucceeded
	woc.wf.Status.Nodes["workflow-template-whalesay-9pk8f-1966833540"] = podNode
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	attribs := attribute.NewSet()

	valWfError, err := testExporter.GetFloat64CounterValue(ctx, woc.wf.Spec.Templates[0].Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InDelta(t, float64(1.0), valWfError, 0.001)

	valTplError, err := testExporter.GetFloat64CounterValue(ctx, woc.wf.Spec.Templates[1].Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InDelta(t, float64(1.0), valTplError, 0.001)
}

func TestDAGTmplMetrics(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wfcset := controller.wfclientset.ArgoprojV1alpha1().Workflows("")
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/dag-tmpl-metrics.yaml")
	_, err := wfcset.Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)

	woc.operate(ctx)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	woc.operate(ctx)

	attribs := attribute.NewSet()
	tmpl := woc.wf.GetTemplateByName("random-int")
	assert.NotNil(t, tmpl)

	val, err := testExporter.GetFloat64HistogramData(ctx, tmpl.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InEpsilon(t, float64(5.0), val.Sum, 0.001)
	assert.Equal(t, uint64(1), val.Count)

	attribs = attribute.NewSet(attribute.String("name", "flakey"), attribute.String("status", "Failed"))
	tmpl = woc.wf.GetTemplateByName("flakey")
	assert.NotNil(t, tmpl)
	valErrCount, err := testExporter.GetFloat64CounterValue(ctx, tmpl.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InDelta(t, float64(1), valErrCount, 0.001)
}

func TestRealtimeWorkflowMetric(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wfcset := controller.wfclientset.ArgoprojV1alpha1().Workflows("")
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/realtime-workflow-metric.yaml")
	_, err := wfcset.Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)

	woc.operate(ctx)

	attribs := attribute.NewSet(attribute.String("label", "foobar"), attribute.String("workflowName", "test-foobar"))
	value, err := testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	// The realtime value is derived from time.Since(Status.StartedAt), and StartedAt
	// carries no monotonic reading, so this reads the wall clock. Two back-to-back
	// collections land in the same wall clock tick on platforms with a coarse timer
	// (~0.5ms on Windows) and report an identical duration, so wait out a tick before
	// asserting the gauge has advanced.
	time.Sleep(10 * time.Millisecond)
	value1, err := testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	t.Logf("%v new %v old", value1, value)
	assert.Greater(t, value1, value)

	ctx = woc.markWorkflowSuccess(ctx)
	value2, err := testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	time.Sleep(10 * time.Millisecond)
	value3, err := testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	// Duration should be same after workflow complete
	assert.InEpsilon(t, value2, value3, 0.001)
}

func TestRealtimeWorkflowMetricReservedNameIsIdempotent(t *testing.T) {
	wf := v1alpha1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: reserved-metric
spec:
  entrypoint: suspend
  metrics:
    prometheus:
      - name: retry_strategy_terminations_total
        help: Duration of workflow
        gauge:
          realtime: true
          value: "{{workflow.duration}}"
  templates:
    - name: suspend
      suspend: {}
status:
  phase: Running
  startedAt: "2026-01-01T00:00:00Z"
`)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.setGlobalRuntimeParameters()
	localScope, realTimeScope := woc.prepareDefaultMetricScope()
	woc.computeMetrics(ctx, woc.execWf.Spec.Metrics.Prometheus, localScope, realTimeScope, true)
	require.True(t, woc.updated)
	require.Equal(t, v1alpha1.Conditions{{
		Type:    v1alpha1.ConditionTypeMetricsError,
		Status:  metav1.ConditionTrue,
		Message: `could not construct metric 'retry_strategy_terminations_total': custom metric name "retry_strategy_terminations_total" is reserved for a controller metric; use a different name`,
	}}, woc.wf.Status.Conditions)

	// A fresh operation reads the persisted condition, as it would after the
	// Workflow update is observed by the informer.
	nextWoc := newWorkflowOperationCtx(ctx, woc.wf, controller)
	nextWoc.setGlobalRuntimeParameters()
	localScope, realTimeScope = nextWoc.prepareDefaultMetricScope()
	nextWoc.computeMetrics(ctx, nextWoc.execWf.Spec.Metrics.Prometheus, localScope, realTimeScope, true)
	assert.Equal(t, woc.wf.Status.Conditions, nextWoc.wf.Status.Conditions)
	assert.False(t, nextWoc.updated, "the same metric error must not cause another Workflow update")
	assert.Equal(t, v1alpha1.WorkflowRunning, nextWoc.wf.Status.Phase)
}

func TestReportMetricEmissionError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		previous    string
		errorString string
		wantMessage string
		wantUpdated bool
		status      metav1.ConditionStatus
	}{
		{name: "duplicate", previous: "first error", errorString: "first error", wantMessage: "first error"},
		{name: "duplicate with commas", previous: "another error, invalid metric, expected gauge, final error", errorString: "invalid metric, expected gauge", wantMessage: "another error, invalid metric, expected gauge, final error"},
		{name: "distinct error", previous: "first error", errorString: "second error", wantMessage: "first error, second error", wantUpdated: true},
		{name: "distinct substring", previous: "invalid metric value", errorString: "metric", wantMessage: "invalid metric value, metric", wantUpdated: true},
		{name: "empty message", errorString: "first error", wantMessage: "first error", wantUpdated: true},
		{name: "restore true status", previous: "first error", errorString: "first error", wantMessage: "first error", wantUpdated: true, status: metav1.ConditionFalse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			status := tc.status
			if status == "" {
				status = metav1.ConditionTrue
			}
			woc := &wfOperationCtx{
				wf: &v1alpha1.Workflow{Status: v1alpha1.WorkflowStatus{Conditions: v1alpha1.Conditions{
					{Type: v1alpha1.ConditionTypeMetricsError, Status: status, Message: tc.previous},
				}}},
				log: logging.RequireLoggerFromContext(ctx),
			}
			woc.reportMetricEmissionError(ctx, tc.errorString)
			assert.Equal(t, v1alpha1.Conditions{{Type: v1alpha1.ConditionTypeMetricsError, Status: metav1.ConditionTrue, Message: tc.wantMessage}}, woc.wf.Status.Conditions)
			assert.Equal(t, tc.wantUpdated, woc.updated)

			// Reporting the error must also preserve unrelated pending changes.
			woc.updated = true
			woc.reportMetricEmissionError(ctx, tc.errorString)
			assert.True(t, woc.updated)
			assert.Equal(t, tc.wantMessage, woc.wf.Status.Conditions[0].Message)
		})
	}
}

func TestRealtimeWorkflowMetricWithGlobalParameters(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wfcset := controller.wfclientset.ArgoprojV1alpha1().Workflows("")
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/realtime-workflow-metric-with-global-parameters.yaml")
	_, err := wfcset.Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)

	woc.operate(ctx)

	attribs := attribute.NewSet(attribute.String("label", "foobar"), attribute.String("workflowName", "test-foobar"))
	_, err = testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
}

func TestProcessedRetryNode(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wfcset := controller.wfclientset.ArgoprojV1alpha1().Workflows("")
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/processed-retry-node.yaml")
	_, err := wfcset.Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)

	woc.operate(ctx)

	attribs := attribute.NewSet(attribute.String("work_unit", "metrics-eg::A"), attribute.String("workflow_result", "Succeeded"))
	value, err := testExporter.GetFloat64CounterValue(ctx, woc.wf.Spec.Templates[1].Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InDelta(t, float64(1), value, 0.001)
}

func TestControllerRestartWithRunningWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wfcset := controller.wfclientset.ArgoprojV1alpha1().Workflows("")
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/suspend-wf-with-metrics.yaml")
	_, err := wfcset.Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)

	woc.operate(ctx)
	attribs := attribute.NewSet(attribute.String("name", "model_a"))
	_, err = testExporter.GetFloat64GaugeValue(ctx, woc.wf.Spec.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
}

func TestRuntimeMetrics(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wfcset := controller.wfclientset.ArgoprojV1alpha1().Workflows("")
	wf := v1alpha1.MustUnmarshalWorkflow("@testdata/operator_metrics/runtime-wf-metrics.yaml")
	_, err := wfcset.Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx) // create step node

	makePodsPhase(ctx, woc, apiv1.PodSucceeded) // pod is successful - manually workflow is succeeded
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx) // node status of previous context

	attribs := attribute.NewSet(attribute.String("playground_id_workflow_counter", "test"), attribute.String("status", "Succeeded"))
	value, err := testExporter.GetFloat64CounterValue(ctx, woc.wf.Spec.Metrics.Prometheus[0].Name, &attribs)
	require.NoError(t, err)
	assert.InDelta(t, float64(1), value, 0.001)
}

var podNameMetricRetried = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: pod-name-metric-retried
  namespace: default
spec:
  entrypoint: work
  templates:
  - name: work
    retryStrategy:
      limit: "2"
    metrics:
      prometheus:
      - name: pod_name_metric_retried_realtime
        help: realtime
        labels:
        - key: pod
          value: "{{pod.name}}"
        gauge:
          realtime: true
          value: "{{duration}}"
      - name: pod_name_metric_retried_completion
        help: completion
        labels:
        - key: pod
          value: "{{pod.name}}"
        - key: status
          value: "{{status}}"
        counter:
          value: "1"
    container:
      image: alpine:3.23
`

// TestPodNameMetricRetried verifies that the metrics of a retried pod
// template resolve {{pod.name}} from its attempts: the realtime gauge,
// registered for the Retry node, carries its first attempt's pod name, and
// each attempt's completion is counted with its own pod name.
func TestPodNameMetricRetried(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := v1alpha1.MustUnmarshalWorkflow(podNameMetricRetried)
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	for range 2 {
		woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
		woc.operate(ctx)
	}
	require.Equal(t, v1alpha1.WorkflowSucceeded, woc.wf.Status.Phase)
	for _, c := range woc.wf.Status.Conditions {
		assert.NotEqual(t, v1alpha1.ConditionTypeMetricsError, c.Type, c.Message)
	}

	pod0, pod1 := woc.getPodName(wf.Name+"(0)", "work"), woc.getPodName(wf.Name+"(1)", "work")
	realtime := attribute.NewSet(attribute.String("pod", pod0))
	_, err := testExporter.GetFloat64GaugeValue(ctx, "pod_name_metric_retried_realtime", &realtime)
	require.NoError(t, err)
	for pod, status := range map[string]string{pod0: "Failed", pod1: "Succeeded"} {
		attribs := attribute.NewSet(attribute.String("pod", pod), attribute.String("status", status))
		count, err := testExporter.GetFloat64CounterValue(ctx, "pod_name_metric_retried_completion", &attribs)
		require.NoError(t, err, status)
		assert.InDelta(t, 1.0, count, 0.001, status)
	}
}
