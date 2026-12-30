package cron

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	ktesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions"
	"github.com/argoproj/argo-workflows/v4/util/humanize"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

// noActorRuntime are the validation options of a workflow controller without an
// actor runtime.
func noActorRuntime() validate.Opts {
	return validate.Opts{ActorRuntime: validate.ActorRuntimeFromConfig(nil)}
}

func TestRunOutstandingWorkflows(t *testing.T) {
	// To ensure consistency, always start at the next 30 second mark
	_, _, sec := time.Now().Clock()
	ctx := logging.TestContext(t.Context())
	var toWait time.Duration
	if sec <= 30 {
		toWait = time.Duration(30-sec) * time.Second
	} else {
		toWait = time.Duration(90-sec) * time.Second
	}
	t.Logf("Waiting %s to start", humanize.Duration(toWait))
	time.Sleep(toWait)

	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/scheduled-wf.yaml", &cronWf)

	// Second value at runtime should be 30-31

	cronWf.Status.LastScheduledTime = &v1.Time{Time: time.Now().Add(-1 * time.Minute)}
	// StartingDeadlineSeconds is after the current second, so cron should be run
	cronWf.Spec.StartingDeadlineSeconds = new(int64(35))
	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())
	missedExecutionTime, err := woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	// The missedExecutionTime should be the last complete minute mark, which we can get with inferScheduledTime
	assert.Equal(t, inferScheduledTime(ctx).Unix(), missedExecutionTime.Unix())

	// StartingDeadlineSeconds is not after the current second, so cron should not be run
	cronWf.Spec.StartingDeadlineSeconds = new(int64(25))
	woc = &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.True(t, missedExecutionTime.IsZero())

	// Same test, but simulate a change to the schedule immediately prior by setting a different last-used-schedule annotation
	// In this case, since a schedule change is detected, not workflow should be run
	woc.cronWf.SetSchedule("0 * * * *")
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.True(t, missedExecutionTime.IsZero())

	// Run the same test in a different timezone
	testTimezone := "Pacific/Niue"
	testLocation, err := time.LoadLocation(testTimezone)
	if err != nil {
		panic(err)
	}
	cronWf.Spec.Timezone = testTimezone
	cronWf.Status.LastScheduledTime = &v1.Time{Time: cronWf.Status.LastScheduledTime.In(testLocation)}

	// StartingDeadlineSeconds is after the current second, so cron should be run
	cronWf.Spec.StartingDeadlineSeconds = new(int64(35))
	woc = &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	// Reset last-used-schedule as if the current schedule has been used before
	woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	// The missedExecutionTime should be the last complete minute mark, which we can get with inferScheduledTime
	assert.Equal(t, inferScheduledTime(ctx).Unix(), missedExecutionTime.Unix())

	// StartingDeadlineSeconds is not after the current second, so cron should not be run
	cronWf.Spec.StartingDeadlineSeconds = new(int64(25))
	woc = &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.True(t, missedExecutionTime.IsZero())

	// Same test, but simulate a change to the schedule immediately prior by setting a different last-used-schedule annotation
	// In this case, since a schedule change is detected, not workflow should be run
	woc.cronWf.SetSchedule("0 * * * *")
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.True(t, missedExecutionTime.IsZero())
}

func getCWFShouldJustHaveStarted(locationStr string, loc *time.Location) v1alpha1.CronWorkflow {
	oneMinuteAgo := time.Now().Add(-1 * time.Minute).In(loc)
	cwf := fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: CronWorkflow
metadata:
  name: start
spec:
  schedules:
    - "%d %d * * *"
  timezone: "%s"
  startingDeadlineSeconds: 120
  workflowSpec:
    entrypoint: whalesay
    templates:
      - name: whalesay
        container:
          image: argoproj/argosay:v2
status:
  lastScheduledTime: "2020-02-28T19:05:00Z"`,
		oneMinuteAgo.Minute(),
		oneMinuteAgo.Hour(),
		locationStr,
	)
	fmt.Printf("%s\n", cwf)
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal([]byte(cwf), &cronWf)
	return cronWf
}

func TestRunOutstandingWorkflowsAcrossTimezones(t *testing.T) {
	// To ensure consistency, always start at the next 30 second mark
	_, _, sec := time.Now().Clock()
	ctx := logging.TestContext(t.Context())
	var toWait time.Duration
	if sec <= 30 {
		toWait = time.Duration(30-sec) * time.Second
	} else {
		toWait = time.Duration(90-sec) * time.Second
	}
	t.Logf("Waiting %s to start", humanize.Duration(toWait))
	time.Sleep(toWait)

	const testLocation = "Pacific/Auckland"
	locAuckland, err := time.LoadLocation(testLocation)
	require.NoError(t, err)
	cronWf := getCWFShouldJustHaveStarted(testLocation, locAuckland)
	// Second value at runtime should be 30-31

	cronWf.Status.LastScheduledTime = &v1.Time{Time: time.Now().Add(-24*time.Hour + -1*time.Minute)}
	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())
	missedExecutionTime, err := woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	// The missedExecutionTime should be the current complete minute mark, which we can get with inferScheduledTime
	assert.Equal(t, inferScheduledTime(ctx).Unix(), missedExecutionTime.Unix()+60)

	// We are assuming local time is not Auckland here
	locHere := time.Now().Local().Location()
	assert.NotEqual(t, locHere, locAuckland, "If you are in New Zealand and this test fails you'll need to modify the test, it's not a real failure")
	cronWf = getCWFShouldJustHaveStarted(testLocation, locHere)
	// Second value at runtime should be 30-31

	cronWf.Status.LastScheduledTime = &v1.Time{Time: time.Now().Add(-24*time.Hour + -1*time.Minute)}
	woc = &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	// We're outside the window for execution now
	assert.True(t, missedExecutionTime.IsZero())
}

type fakeLister []*v1alpha1.Workflow

func (f fakeLister) List() ([]*v1alpha1.Workflow, error) {
	return f, nil
}

var _ util.WorkflowLister = &fakeLister{}

func TestCronWorkflowConditionSubmissionError(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/invalid-wf.yaml", &cronWf)

	cs := fake.NewClientset()
	testMetrics, err := metrics.New(logging.TestContext(t.Context()), telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)
	woc := &cronWfOperationCtx{
		validateOpts:      noActorRuntime,
		wfClientset:       cs,
		wfClient:          cs.ArgoprojV1alpha1().Workflows(""),
		cronWfIf:          cs.ArgoprojV1alpha1().CronWorkflows(""),
		cronWf:            &cronWf,
		log:               logging.RequireLoggerFromContext(ctx),
		metrics:           testMetrics,
		scheduledTimeFunc: inferScheduledTime,
		ctx:               ctx,
	}
	woc.Run()

	assert.Len(t, woc.cronWf.Status.Conditions, 1)
	submissionErrorCond := woc.cronWf.Status.Conditions[0]
	assert.Equal(t, v1.ConditionTrue, submissionErrorCond.Status)
	assert.Equal(t, v1alpha1.ConditionTypeSpecError, submissionErrorCond.Type)
	assert.Contains(t, submissionErrorCond.Message, "'bad template name' is invalid")
}

func TestSpecError(t *testing.T) {
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/spec-error.yaml", &cronWf)

	cs := fake.NewClientset()
	ctx := logging.TestContext(t.Context())
	testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)
	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		wfClientset:  cs,
		wfClient:     cs.ArgoprojV1alpha1().Workflows(""),
		cronWfIf:     cs.ArgoprojV1alpha1().CronWorkflows(""),
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
		metrics:      testMetrics,
	}

	err = woc.validateCronWorkflow(ctx)
	require.Error(t, err)
	assert.Len(t, woc.cronWf.Status.Conditions, 1)
	submissionErrorCond := woc.cronWf.Status.Conditions[0]
	assert.Equal(t, v1.ConditionTrue, submissionErrorCond.Status)
	assert.Equal(t, v1alpha1.ConditionTypeSpecError, submissionErrorCond.Type)
	assert.Contains(t, submissionErrorCond.Message, "cron schedule 10 * * 12737123 * is malformed: end of range (12737123) above maximum (12): 12737123")
}

func TestScheduleTimeParam(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/scheduled-wf.yaml", &cronWf)

	cs := fake.NewClientset()
	testMetrics, _ := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	woc := &cronWfOperationCtx{
		validateOpts:      noActorRuntime,
		wfClientset:       cs,
		wfClient:          cs.ArgoprojV1alpha1().Workflows(""),
		cronWfIf:          cs.ArgoprojV1alpha1().CronWorkflows(""),
		cronWf:            &cronWf,
		log:               logging.RequireLoggerFromContext(ctx),
		metrics:           testMetrics,
		scheduledTimeFunc: inferScheduledTime,
		ctx:               ctx,
	}
	woc.Run()
	wsl, err := cs.ArgoprojV1alpha1().Workflows("").List(ctx, v1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, wsl.Items.Len())
	wf := wsl.Items[0]
	assert.NotNil(t, wf)
	assert.Len(t, wf.GetAnnotations(), 1)
	assert.NotEmpty(t, wf.GetAnnotations()[common.AnnotationKeyCronWfScheduledTime])
}

func TestLastUsedSchedule(t *testing.T) {
	var cronWf v1alpha1.CronWorkflow
	ctx := logging.TestContext(t.Context())
	v1alpha1.MustUnmarshal("@testdata/last-used-schedule.yaml", &cronWf)

	cs := fake.NewClientset()
	testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)
	woc := &cronWfOperationCtx{
		validateOpts:      noActorRuntime,
		wfClientset:       cs,
		wfClient:          cs.ArgoprojV1alpha1().Workflows(""),
		cronWfIf:          cs.ArgoprojV1alpha1().CronWorkflows(""),
		cronWf:            &cronWf,
		log:               logging.RequireLoggerFromContext(ctx),
		metrics:           testMetrics,
		scheduledTimeFunc: inferScheduledTime,
	}

	missedExecutionTime, err := woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.Equal(t, time.Time{}, missedExecutionTime)

	woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())

	require.NotNil(t, woc.cronWf.Annotations)
	assert.Equal(t, woc.cronWf.Spec.GetScheduleWithTimezoneString(), woc.cronWf.GetLatestSchedule())
}

func TestMissedScheduleAfterCronScheduleWithForbid(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/forbid-missed-schedule.yaml", &cronWf)
	// StartingDeadlineSeconds is after the current second, so cron should be run
	// startingDeadlineSeconds := int64(35)
	// cronWf.Spec.StartingDeadlineSeconds = &startingDeadlineSeconds
	t.Run("ForbiddenWithMissedScheduleAfterCron", func(t *testing.T) {
		cronWf.Spec.StartingDeadlineSeconds = nil
		woc := &cronWfOperationCtx{
			validateOpts: noActorRuntime,
			cronWf:       &cronWf,
			log:          logging.RequireLoggerFromContext(ctx),
		}
		woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())
		missedExecutionTime, err := woc.shouldOutstandingWorkflowsBeRun(ctx)
		require.NoError(t, err)
		assert.True(t, missedExecutionTime.IsZero())
	})
}

func TestMultipleSchedules(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/multiple-schedules-wf.yaml", &cronWf)

	cs := fake.NewClientset()
	testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)
	woc := &cronWfOperationCtx{
		validateOpts:      noActorRuntime,
		wfClientset:       cs,
		wfClient:          cs.ArgoprojV1alpha1().Workflows(""),
		cronWfIf:          cs.ArgoprojV1alpha1().CronWorkflows(""),
		cronWf:            &cronWf,
		log:               logging.RequireLoggerFromContext(ctx),
		metrics:           testMetrics,
		scheduledTimeFunc: inferScheduledTime,
		ctx:               ctx,
	}
	woc.Run()
	wsl, err := cs.ArgoprojV1alpha1().Workflows("").List(ctx, v1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, wsl.Items.Len())
	wf := wsl.Items[0]
	assert.NotNil(t, wf)
	assert.Len(t, wf.GetAnnotations(), 1)
	assert.NotEmpty(t, wf.GetAnnotations()[common.AnnotationKeyCronWfScheduledTime])
}

func TestSpecErrorWithEmptySchedules(t *testing.T) {
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/spec-err-with-empty-schedules.yaml", &cronWf)

	cs := fake.NewClientset()
	ctx := logging.TestContext(t.Context())
	testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)
	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		wfClientset:  cs,
		wfClient:     cs.ArgoprojV1alpha1().Workflows(""),
		cronWfIf:     cs.ArgoprojV1alpha1().CronWorkflows(""),
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
		metrics:      testMetrics,
	}

	err = woc.validateCronWorkflow(ctx)
	require.Error(t, err)
	assert.Len(t, woc.cronWf.Status.Conditions, 1)
	submissionErrorCond := woc.cronWf.Status.Conditions[0]
	assert.Equal(t, v1.ConditionTrue, submissionErrorCond.Status)
	assert.Equal(t, v1alpha1.ConditionTypeSpecError, submissionErrorCond.Type)
	assert.Contains(t, submissionErrorCond.Message, "cron workflow must have at least one schedule")
}

func TestSpecErrorWithValidAndInvalidSchedules(t *testing.T) {
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/spec-err-with-valid-and-invalid-schedules.yaml", &cronWf)

	cs := fake.NewClientset()
	ctx := logging.TestContext(t.Context())
	testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)
	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		wfClientset:  cs,
		wfClient:     cs.ArgoprojV1alpha1().Workflows(""),
		cronWfIf:     cs.ArgoprojV1alpha1().CronWorkflows(""),
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
		metrics:      testMetrics,
	}

	err = woc.validateCronWorkflow(ctx)
	require.Error(t, err)
	assert.Len(t, woc.cronWf.Status.Conditions, 1)
	submissionErrorCond := woc.cronWf.Status.Conditions[0]
	assert.Equal(t, v1.ConditionTrue, submissionErrorCond.Status)
	assert.Equal(t, v1alpha1.ConditionTypeSpecError, submissionErrorCond.Type)
	assert.Contains(t, submissionErrorCond.Message, "cron schedule 10 * * 12737123 * is malformed: end of range (12737123) above maximum (12): 12737123")
}

// TestRunOutstandingWorkflows is the same test as TestRunOutstandingWorkflows but using multiple schedules configured
func TestRunOutstandingWorkflowsWithMultipleSchedules(t *testing.T) {
	// To ensure consistency, always start at the next 30 second mark
	_, _, sec := time.Now().Clock()
	ctx := logging.TestContext(t.Context())
	var toWait time.Duration
	if sec <= 30 {
		toWait = time.Duration(30-sec) * time.Second
	} else {
		toWait = time.Duration(90-sec) * time.Second
	}
	t.Logf("Waiting %s to start", humanize.Duration(toWait))
	time.Sleep(toWait)

	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/multiple-schedules-wf.yaml", &cronWf)

	// Second value at runtime should be 30-31

	cronWf.Status.LastScheduledTime = &v1.Time{Time: time.Now().Add(-1 * time.Minute)}
	// StartingDeadlineSeconds is after the current second, so cron should be run
	startingDeadlineSeconds := int64(35)
	cronWf.Spec.StartingDeadlineSeconds = &startingDeadlineSeconds
	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())
	missedExecutionTime, err := woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	// The missedExecutionTime should be the last complete minute mark, which we can get with inferScheduledTime
	assert.Equal(t, inferScheduledTime(ctx).Unix(), missedExecutionTime.Unix())

	// StartingDeadlineSeconds is not after the current second, so cron should not be run
	startingDeadlineSeconds = int64(25)
	cronWf.Spec.StartingDeadlineSeconds = &startingDeadlineSeconds
	woc = &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.True(t, missedExecutionTime.IsZero())

	// Same test, but simulate a change to the schedule immediately prior by setting a different last-used-schedule annotation
	// In this case, since a schedule change is detected, not workflow should be run
	woc.cronWf.SetSchedules([]string{"0 * * * *,1 * * * *"})
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.True(t, missedExecutionTime.IsZero())

	// Run the same test in a different timezone
	testTimezone := "Pacific/Niue"
	testLocation, err := time.LoadLocation(testTimezone)
	if err != nil {
		panic(err)
	}
	cronWf.Spec.Timezone = testTimezone
	cronWf.Status.LastScheduledTime = &v1.Time{Time: cronWf.Status.LastScheduledTime.In(testLocation)}

	// StartingDeadlineSeconds is after the current second, so cron should be run
	startingDeadlineSeconds = int64(35)
	cronWf.Spec.StartingDeadlineSeconds = &startingDeadlineSeconds
	woc = &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	// Reset last-used-schedule as if the current schedule has been used before
	woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	// The missedExecutionTime should be the last complete minute mark, which we can get with inferScheduledTime
	assert.Equal(t, inferScheduledTime(ctx).Unix(), missedExecutionTime.Unix())

	// StartingDeadlineSeconds is not after the current second, so cron should not be run
	startingDeadlineSeconds = int64(25)
	cronWf.Spec.StartingDeadlineSeconds = &startingDeadlineSeconds
	woc = &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.True(t, missedExecutionTime.IsZero())

	// Same test, but simulate a change to the schedule immediately prior by setting a different last-used-schedule annotation
	// In this case, since a schedule change is detected, not workflow should be run
	woc.cronWf.SetSchedules([]string{"0 * * * *,1 * * * *"})
	missedExecutionTime, err = woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.True(t, missedExecutionTime.IsZero())
}

func TestEvaluateWhen(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/scheduled-wf.yaml", &cronWf)

	cronWf.Spec.When = "{{= cronworkflow.lastScheduledTime == nil || ( (now() - cronworkflow.lastScheduledTime).Seconds() > 30) }}"
	result, err := evalWhen(ctx, &cronWf)
	require.NoError(t, err)
	assert.True(t, result)

	cronWf.Spec.When = "{{= cronworkflow.lastScheduledTime == nil && ( (now() - cronworkflow.lastScheduledTime).Seconds() < 30) }}"
	result, err = evalWhen(ctx, &cronWf)
	require.NoError(t, err)
	assert.False(t, result)

	cronWf.Spec.When = "{{= cronworkflow.lastScheduledTime != nil }}"
	result, err = evalWhen(ctx, &cronWf)
	require.NoError(t, err)
	assert.True(t, result)

	cronWf.Status.LastScheduledTime = nil
	cronWf.Spec.When = "{{= cronworkflow.lastScheduledTime == nil }}"
	result, err = evalWhen(ctx, &cronWf)
	require.NoError(t, err)
	assert.True(t, result)

	cronWf.Status.LastScheduledTime = &v1.Time{Time: time.Now().Add(time.Minute * -30)}
	cronWf.Spec.When = "{{= (now() - cronworkflow.lastScheduledTime).Minutes() >= 30 }}"
	result, err = evalWhen(ctx, &cronWf)
	require.NoError(t, err)
	assert.True(t, result)

	cronWf.Spec.When = "{{= (now() - cronworkflow.lastScheduledTime).Minutes() <  50 }}"
	result, err = evalWhen(ctx, &cronWf)
	require.NoError(t, err)
	assert.True(t, result)
}

func TestEvaluateWhenUnresolvedOutside(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/scheduled-wf.yaml", &cronWf)
	param := v1alpha1.Parameter{Name: "scheduled-time", Value: v1alpha1.AnyStringPtr("{{workflow.scheduledTime}}")}
	params := []v1alpha1.Parameter{param}
	argument := v1alpha1.Arguments{Parameters: params}
	cronWf.Spec.WorkflowSpec.Arguments = argument

	cronWf.Status.LastScheduledTime = &v1.Time{Time: time.Now().Add(time.Minute * -30)}
	cronWf.Spec.When = "{{= (now() - cronworkflow.lastScheduledTime).Minutes() >= 30 }}"
	result, err := evalWhen(ctx, &cronWf)
	require.NoError(t, err)
	assert.True(t, result)
}

// Namespace defaults are looked up per namespace rather than fixed at controller startup,
// so what matters is that the CronWorkflow's own namespace reaches the resolver.
func TestCronWorkflowDefaultsResolvedPerNamespace(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/scheduled-wf.yaml", &cronWf)

	t.Run("NilResolverIsTolerated", func(t *testing.T) {
		woc := &cronWfOperationCtx{validateOpts: noActorRuntime, cronWf: &cronWf, log: logging.RequireLoggerFromContext(ctx)}
		wfDefaults, err := woc.workflowDefaults(ctx)
		require.NoError(t, err)
		assert.Nil(t, wfDefaults)
	})

	t.Run("ResolvedForTheCronWorkflowsNamespace", func(t *testing.T) {
		var asked string
		woc := &cronWfOperationCtx{
			validateOpts: noActorRuntime,
			cronWf:       &cronWf,
			log:          logging.RequireLoggerFromContext(ctx),
			wfDefaults: func(_ context.Context, namespace string) (*v1alpha1.Workflow, error) {
				asked = namespace
				return &v1alpha1.Workflow{Spec: v1alpha1.WorkflowSpec{ServiceAccountName: "from-namespace"}}, nil
			},
		}
		wfDefaults, err := woc.workflowDefaults(ctx)
		require.NoError(t, err)
		assert.Equal(t, cronWf.Namespace, asked, "defaults must be resolved for the CronWorkflow's own namespace")
		require.NotNil(t, wfDefaults)
		assert.Equal(t, "from-namespace", wfDefaults.Spec.ServiceAccountName)
	})
}

// A broken namespace defaults ConfigMap must surface on the CronWorkflow rather than being
// skipped, which is the same fail-loudly behaviour ordinary workflows get.
func TestCronWorkflowDefaultsErrorSurfacesOnValidate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/scheduled-wf.yaml", &cronWf)

	cs := fake.NewClientset()
	testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)

	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		wfClientset:  cs,
		wfClient:     cs.ArgoprojV1alpha1().Workflows(""),
		cronWfIf:     cs.ArgoprojV1alpha1().CronWorkflows(""),
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
		metrics:      testMetrics,
		wfDefaults: func(context.Context, string) (*v1alpha1.Workflow, error) {
			return nil, fmt.Errorf("namespace has 2 ConfigMaps labelled workflows.argoproj.io/configmap-type=WorkflowDefaults")
		},
	}

	err = woc.validateCronWorkflow(ctx)
	require.Error(t, err, "an unusable namespace defaults ConfigMap must not be silently skipped")
	require.Len(t, woc.cronWf.Status.Conditions, 1)
	assert.Equal(t, v1alpha1.ConditionTypeSpecError, woc.cronWf.Status.Conditions[0].Type)
	assert.Contains(t, woc.cronWf.Status.Conditions[0].Message, "WorkflowDefaults")
}

func TestTerminateOutstandingWorkflowsCreatesActions(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/spec-error.yaml", &cronWf)
	cronWf.Namespace = "argo"
	cronWf.Labels = map[string]string{common.LabelKeyControllerInstanceID: "my-instance"}
	cronWf.Status.Active = []corev1.ObjectReference{{Name: "hello-world-1", UID: "uid-1"}, {Name: "hello-world-2", UID: "uid-2"}}

	cs := fake.NewClientset()
	cs.PrependReactor("create", "workflowactions", func(action ktesting.Action) (bool, runtime.Object, error) {
		a := action.(ktesting.CreateAction).GetObject().(*v1alpha1.WorkflowAction)
		if a.Name == "" && a.GenerateName != "" {
			a.Name = a.GenerateName + rand.String(5)
		}
		return false, nil, nil
	})
	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		wfClientset:  cs,
		wfClient:     cs.ArgoprojV1alpha1().Workflows("argo"),
		cronWfIf:     cs.ArgoprojV1alpha1().CronWorkflows("argo"),
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}

	// Replace no longer patches spec.shutdown (a second writer of the workflow, and deprecated):
	// it requests a Terminate WorkflowAction per active workflow, pinned by UID and carrying the
	// instance ID so the controller's filtered informer sees it
	require.NoError(t, woc.terminateOutstandingWorkflows(ctx))

	actions, err := cs.ArgoprojV1alpha1().WorkflowActions("argo").List(ctx, v1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, actions.Items, 2)
	uids := map[string]types.UID{"hello-world-1": "uid-1", "hello-world-2": "uid-2"}
	for _, a := range actions.Items {
		assert.Equal(t, v1alpha1.ActionTypeTerminate, a.Spec.Action)
		assert.Equal(t, "my-instance", a.Labels[common.LabelKeyControllerInstanceID])
		assert.Equal(t, "hello-world", a.Labels[common.LabelKeyCronWorkflow])
		assert.Equal(t, uids[a.Spec.WorkflowRef.Name], a.Spec.WorkflowRef.UID)
	}
}

func TestTerminateOutstandingWorkflowsRetriesTransientErrors(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal("@testdata/spec-error.yaml", &cronWf)
	cronWf.Namespace = "argo"
	cronWf.Status.Active = []corev1.ObjectReference{{Name: "hello-world-1", UID: "uid-1"}}

	cs := fake.NewClientset()
	attempts := 0
	cs.PrependReactor("create", "workflowactions", func(action ktesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts == 1 {
			return true, nil, apierrors.NewServiceUnavailable("try again")
		}
		a := action.(ktesting.CreateAction).GetObject().(*v1alpha1.WorkflowAction)
		a.Name = a.GenerateName + rand.String(5)
		return false, nil, nil
	})
	woc := &cronWfOperationCtx{
		validateOpts: noActorRuntime,
		wfClientset:  cs,
		wfClient:     cs.ArgoprojV1alpha1().Workflows("argo"),
		cronWfIf:     cs.ArgoprojV1alpha1().CronWorkflows("argo"),
		cronWf:       &cronWf,
		log:          logging.RequireLoggerFromContext(ctx),
	}

	// one transient API error must not fail the run policy, which would skip the scheduled run
	require.NoError(t, woc.terminateOutstandingWorkflows(ctx))

	actions, err := cs.ArgoprojV1alpha1().WorkflowActions("argo").List(ctx, v1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, actions.Items, 1)
	assert.Equal(t, "hello-world-1", actions.Items[0].Spec.WorkflowRef.Name)

	// an error that retrying can't fix is returned
	cs.PrependReactor("create", "workflowactions", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "workflowactions"}, "", errors.New("no"))
	})
	require.Error(t, woc.terminateOutstandingWorkflows(ctx))
}

// TestActorCronWorkflow checks that a CronWorkflow the workflow controller
// can't run, for its actor template, starts no run, and so doesn't terminate
// the active one to replace it, and that one it can run does both.
func TestActorCronWorkflow(t *testing.T) {
	for name, tc := range map[string]struct {
		opts func() validate.Opts
		runs int
	}{
		"no runtime": {noActorRuntime, 0},
		"runtime":    {func() validate.Opts { return validate.Opts{ActorRuntime: &validate.ActorRuntimeInfo{Configured: true}} }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
			require.NoError(t, err)
			var cronWf v1alpha1.CronWorkflow
			v1alpha1.MustUnmarshal(`
metadata: {name: actor, namespace: argo}
spec:
  schedules: ["0 * * * *"]
  concurrencyPolicy: Replace
  workflowSpec:
    entrypoint: main
    templates:
    - name: main
      actor:
        image: my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000
        command: ["true"]
status:
  active: [{name: actor-1, namespace: argo, uid: uid-1}]
`, &cronWf)
			cs := fake.NewClientset(cronWf.DeepCopy())
			woc := newCronWfOperationCtx(ctx, &cronWf, cs, testMetrics, nil, nil, nil, tc.opts)

			woc.run(ctx, time.Now())

			actions, err := cs.ArgoprojV1alpha1().WorkflowActions("argo").List(ctx, v1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, actions.Items, tc.runs, "the active run is terminated only to be replaced")
			wfs, err := cs.ArgoprojV1alpha1().Workflows("argo").List(ctx, v1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, wfs.Items, tc.runs)
			if tc.runs > 0 {
				assert.NotNil(t, woc.cronWf.Status.LastScheduledTime)
				assert.Empty(t, woc.cronWf.Status.Conditions)
				return
			}
			assert.Nil(t, woc.cronWf.Status.LastScheduledTime)
			require.Len(t, woc.cronWf.Status.Conditions, 1)
			assert.Equal(t, v1alpha1.ConditionTypeSpecError, woc.cronWf.Status.Conditions[0].Type)
			assert.Contains(t, woc.cronWf.Status.Conditions[0].Message, "the workflow controller has no actor runtime")
		})
	}
}

// TestActorTemplateAtSubmission checks a run whose WorkflowTemplate gets an
// actor template after the scheduler checked its cached copy: it isn't
// submitted, and stays due within startingDeadlineSeconds.
func TestActorTemplateAtSubmission(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)
	template := func(run string) *v1alpha1.WorkflowTemplate {
		return v1alpha1.MustUnmarshalWorkflowTemplate(`
metadata: {name: shared, namespace: argo}
spec:
  entrypoint: main
  templates: [{name: main, ` + run + `}]
`)
	}
	var cronWf v1alpha1.CronWorkflow
	v1alpha1.MustUnmarshal(`
metadata: {name: actor, namespace: argo}
spec:
  schedules: ["0 * * * *"]
  startingDeadlineSeconds: 3600
  workflowSpec: {workflowTemplateRef: {name: shared}}
`, &cronWf)
	cronWf.SetSchedules(cronWf.Spec.GetSchedulesWithTimezone())
	cronWf.Status.LastScheduledTime = &v1.Time{Time: time.Now().Add(-2 * time.Hour)}
	cs := fake.NewClientset(cronWf.DeepCopy(), template(`actor: {image: "my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000", command: ["true"]}`))
	informers := externalversions.NewSharedInformerFactory(cs, 0).Argoproj().V1alpha1()
	cached, err := runtime.DefaultUnstructuredConverter.ToUnstructured(template("container: {image: alpine}"))
	require.NoError(t, err)
	require.NoError(t, informers.WorkflowTemplates().Informer().GetStore().Add(&unstructured.Unstructured{Object: cached}))
	woc := &cronWfOperationCtx{
		validateOpts:    noActorRuntime,
		wfClientset:     cs,
		wfClient:        cs.ArgoprojV1alpha1().Workflows("argo"),
		cronWfIf:        cs.ArgoprojV1alpha1().CronWorkflows("argo"),
		wftmplInformer:  informers.WorkflowTemplates(),
		cwftmplInformer: informers.ClusterWorkflowTemplates(),
		cronWf:          &cronWf,
		log:             logging.RequireLoggerFromContext(ctx),
		metrics:         testMetrics,
		ctx:             ctx,
	}

	woc.run(ctx, time.Now())

	wfs, err := cs.ArgoprojV1alpha1().Workflows("argo").List(ctx, v1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, wfs.Items)
	due, err := woc.shouldOutstandingWorkflowsBeRun(ctx)
	require.NoError(t, err)
	assert.False(t, due.IsZero(), "the run stays due")
	require.Len(t, woc.cronWf.Status.Conditions, 1)
	assert.Equal(t, v1alpha1.ConditionTypeSubmissionError, woc.cronWf.Status.Conditions[0].Type)
	assert.Contains(t, woc.cronWf.Status.Conditions[0].Message, "the workflow controller has no actor runtime")
}

// If the Workflow for a scheduled time already exists, that run already happened and only the
// bookkeeping was lost (for example the status patch failed during an API server outage).
// The CronWorkflow must still record it, or the same run keeps showing up as missed and is
// submitted a second time once the first Workflow is gone. See #14719.
func TestRunRecordsLastScheduledTimeWhenWorkflowAlreadyExists(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	testMetrics, err := metrics.New(ctx, telemetry.TestScopeName, telemetry.TestScopeName, &telemetry.MetricsConfig{}, metrics.Callbacks{})
	require.NoError(t, err)

	scheduledRuntime := time.Now().UTC().Truncate(time.Hour)

	newWoc := func(t *testing.T, lastScheduledTime *v1.Time) (*cronWfOperationCtx, *fake.Clientset) {
		t.Helper()
		var cronWf v1alpha1.CronWorkflow
		v1alpha1.MustUnmarshal("@testdata/scheduled-wf.yaml", &cronWf)
		cronWf.Spec.Schedules = []string{"0 * * * *"}
		cronWf.Spec.Timezone = "UTC"
		cronWf.Spec.StartingDeadlineSeconds = new(int64(2 * 60 * 60))
		cronWf.Status.LastScheduledTime = lastScheduledTime
		cronWf.SetSchedule(cronWf.Spec.GetScheduleWithTimezoneString())

		existing := &v1alpha1.Workflow{ObjectMeta: v1.ObjectMeta{
			Name:      getChildWorkflowName(cronWf.Name, scheduledRuntime),
			Namespace: cronWf.Namespace,
		}}
		cs := fake.NewClientset(cronWf.DeepCopy(), existing)
		return &cronWfOperationCtx{
			validateOpts: noActorRuntime,
			wfClientset:  cs,
			wfClient:     cs.ArgoprojV1alpha1().Workflows(cronWf.Namespace),
			cronWfIf:     cs.ArgoprojV1alpha1().CronWorkflows(cronWf.Namespace),
			cronWf:       &cronWf,
			log:          logging.RequireLoggerFromContext(ctx),
			metrics:      testMetrics,
			ctx:          ctx,
		}, cs
	}

	t.Run("RecordsTheRunThatAlreadyHappened", func(t *testing.T) {
		woc, cs := newWoc(t, &v1.Time{Time: scheduledRuntime.Add(-time.Hour)})

		woc.run(ctx, scheduledRuntime)

		persisted, err := cs.ArgoprojV1alpha1().CronWorkflows(woc.cronWf.Namespace).Get(ctx, woc.cronWf.Name, v1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, persisted.Status.LastScheduledTime)
		assert.Equal(t, scheduledRuntime.Unix(), persisted.Status.LastScheduledTime.Unix(),
			"the existing Workflow is proof this run happened, so lastScheduledTime must move to it")
		assert.Empty(t, persisted.Status.Conditions, "an already-existing Workflow is not a submission error")

		missed, err := woc.shouldOutstandingWorkflowsBeRun(ctx)
		require.NoError(t, err)
		assert.True(t, missed.IsZero(), "the run must not be reported as missed again, got %v", missed)

		wfs, err := cs.ArgoprojV1alpha1().Workflows(woc.cronWf.Namespace).List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.Len(t, wfs.Items, 1)
	})

	t.Run("DoesNotMoveLastScheduledTimeBackwards", func(t *testing.T) {
		later := scheduledRuntime.Add(time.Hour)
		woc, cs := newWoc(t, &v1.Time{Time: later})

		woc.run(ctx, scheduledRuntime)

		persisted, err := cs.ArgoprojV1alpha1().CronWorkflows(woc.cronWf.Namespace).Get(ctx, woc.cronWf.Name, v1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, persisted.Status.LastScheduledTime)
		assert.Equal(t, later.Unix(), persisted.Status.LastScheduledTime.Unix())
	})

	t.Run("RecordsWhenNeverScheduledBefore", func(t *testing.T) {
		woc, cs := newWoc(t, nil)

		woc.run(ctx, scheduledRuntime)

		persisted, err := cs.ArgoprojV1alpha1().CronWorkflows(woc.cronWf.Namespace).Get(ctx, woc.cronWf.Name, v1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, persisted.Status.LastScheduledTime)
		assert.Equal(t, scheduledRuntime.Unix(), persisted.Status.LastScheduledTime.Unix())
	})
}
