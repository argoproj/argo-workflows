package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// podArgs returns the main container's first argument of every pod.
func podArgs(ctx context.Context, t *testing.T, woc *wfOperationCtx) []string {
	t.Helper()
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	var args []string
	for _, pod := range pods.Items {
		for _, c := range pod.Spec.Containers {
			if c.Name == "main" {
				args = append(args, c.Args[0])
			}
		}
	}
	return args
}

const lastRetryReenteredPodWorkflow = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: lastretry-reentered-pod
spec:
  entrypoint: main
  templates:
  - name: main
    retryStrategy:
      limit: 3
    container:
      image: alpine
      command: [echo]
      args: ["retries={{retries}} status={{lastRetry.status}} exitCode={{lastRetry.exitCode}} exitCodes={{lastRetry.exitCodes}}"]
`

// TestLastRetryOfReenteredPodAttempt checks that lastRetry describes
// the attempt before the current one when the current attempt is re-entered
// before its pod exists: here, attempt 1's pod is first refused by a quota.
func TestLastRetryOfReenteredPodAttempt(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(lastRetryReenteredPodWorkflow)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	rejectPods := false
	controller.kubeclientset.(*fake.Clientset).PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if rejectPods {
			return true, nil, apierr.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("exceeded quota"))
		}
		return false, nil, nil
	})

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, []string{"retries=0 status= exitCode=0 exitCodes="}, podArgs(ctx, t, woc))

	// Attempt 0 fails; attempt 1's pod is refused, so attempt 1 stays Pending.
	makePodsPhase(ctx, woc, apiv1.PodFailed, withExitCode(1))
	rejectPods = true
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	attempt := woc.wf.Status.Nodes.FindByName("lastretry-reentered-pod(1)")
	require.NotNil(t, attempt)
	require.Equal(t, wfv1.NodePending, attempt.Phase)
	require.Len(t, podArgs(ctx, t, woc), 1)

	// Attempt 1 is re-entered and its pod created: lastRetry is attempt 0.
	rejectPods = false
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	assert.ElementsMatch(t, []string{
		"retries=0 status= exitCode=0 exitCodes=",
		"retries=1 status=Failed exitCode=1 exitCodes=1",
	}, podArgs(ctx, t, woc))
}

const lastRetryReenteredStepsWorkflow = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: lastretry-reentered-steps
spec:
  entrypoint: main
  templates:
  - name: main
    retryStrategy:
      limit: 3
    steps:
    - - name: first
        template: echo
        arguments:
          parameters:
          - name: msg
            value: first
    - - name: second
        template: echo
        arguments:
          parameters:
          - name: msg
            value: "retries={{retries}} status={{lastRetry.status}} exitCode={{lastRetry.exitCode}} exitCodes={{lastRetry.exitCodes}}"
  - name: echo
    inputs:
      parameters:
      - name: msg
    container:
      image: alpine
      command: [echo]
      args: ["{{inputs.parameters.msg}}"]
`

const lastRetryReenteredDAGWorkflow = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: lastretry-reentered-dag
spec:
  entrypoint: main
  templates:
  - name: main
    retryStrategy:
      limit: 3
    dag:
      tasks:
      - name: first
        template: echo
        arguments:
          parameters:
          - name: msg
            value: first
      - name: second
        depends: first
        template: echo
        arguments:
          parameters:
          - name: msg
            value: "retries={{retries}} status={{lastRetry.status}} exitCode={{lastRetry.exitCode}} exitCodes={{lastRetry.exitCodes}}"
  - name: echo
    inputs:
      parameters:
      - name: msg
    container:
      image: alpine
      command: [echo]
      args: ["{{inputs.parameters.msg}}"]
`

// TestLastRetryOfReenteredStepsAndDAGAttempt checks that lastRetry describes
// the attempt before the current one in a Steps or DAG template with a
// retryStrategy, which is re-entered on every operation while it runs: the
// second step or task starts on a later operation of the first attempt, which
// has no previous attempt to describe.
func TestLastRetryOfReenteredStepsAndDAGAttempt(t *testing.T) {
	for name, manifest := range map[string]string{
		"steps": lastRetryReenteredStepsWorkflow,
		"dag":   lastRetryReenteredDAGWorkflow,
	} {
		t.Run(name, func(t *testing.T) {
			wf := wfv1.MustUnmarshalWorkflow(manifest)
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx, wf)
			defer cancel()

			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)
			assert.Equal(t, []string{"first"}, podArgs(ctx, t, woc))

			makePodsPhase(ctx, woc, apiv1.PodSucceeded)
			woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
			woc.operate(ctx)
			assert.ElementsMatch(t, []string{
				"first",
				"retries=0 status= exitCode=0 exitCodes=",
			}, podArgs(ctx, t, woc))
		})
	}
}
