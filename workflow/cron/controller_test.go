package cron

import (
	"testing"

	"github.com/argoproj/pkg/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// A Workflow in another namespace that names a CronWorkflow as its owner is not that CronWorkflow's child.
// The grouped children feed the history limit, status.active and, through status.active, the Forbid and Replace
// concurrency policies, so each must leave the same-named Workflows in the CronWorkflow's namespace alone.
func TestSyncAllIgnoresOwnerReferencesFromOtherNamespaces(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	const cronWfYAML = `apiVersion: argoproj.io/v1alpha1
kind: CronWorkflow
metadata:
  name: my-cron
  namespace: ns-b
  uid: my-cron-uid
spec:
  schedules:
    - "0 0 1 1 *"
  successfulJobsHistoryLimit: 0
`
	var cronWf unstructured.Unstructured
	v1alpha1.MustUnmarshal(cronWfYAML, &cronWf)
	child := func(namespace, name string, phase v1alpha1.WorkflowPhase) *v1alpha1.Workflow {
		return &v1alpha1.Workflow{
			ObjectMeta: v1.ObjectMeta{
				Name:            name,
				Namespace:       namespace,
				UID:             types.UID(namespace + "-" + name),
				Labels:          map[string]string{common.LabelKeyCronWorkflow: cronWf.GetName()},
				OwnerReferences: []v1.OwnerReference{*v1.NewControllerRef(&cronWf, v1alpha1.SchemeGroupVersion.WithKind(workflow.CronWorkflowKind))},
			},
			Status: v1alpha1.WorkflowStatus{Phase: phase},
		}
	}
	unowned := func(name string) *v1alpha1.Workflow {
		return &v1alpha1.Workflow{
			ObjectMeta: v1.ObjectMeta{Name: name, Namespace: "ns-b", UID: types.UID("ns-b-" + name)},
			Status:     v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowRunning},
		}
	}
	wfs := fakeLister{
		child("ns-b", "my-cron-1", v1alpha1.WorkflowSucceeded),
		child("ns-a", "unrelated", v1alpha1.WorkflowSucceeded),
		child("ns-a", "unrelated-running", v1alpha1.WorkflowRunning),
		unowned("unrelated"),
		unowned("unrelated-running"),
	}
	objs := []runtime.Object{v1alpha1.MustUnmarshalCronWorkflow(cronWfYAML)}
	for _, wf := range wfs {
		objs = append(objs, wf)
	}
	cs := fake.NewSimpleClientset(objs...)
	cc := &Controller{
		wfClientset:    cs,
		wfLister:       wfs,
		cronWfInformer: dynamicinformer.NewFilteredDynamicInformer(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), v1alpha1.SchemeGroupVersion.WithResource(workflow.CronWorkflowPlural), "", 0, cache.Indexers{}, nil),
		keyLock:        sync.NewKeyLock(),
		logger:         logging.RequireLoggerFromContext(ctx),
	}
	require.NoError(t, cc.cronWfInformer.Informer().GetStore().Add(&cronWf))

	cc.syncAll(ctx)

	_, err := cs.ArgoprojV1alpha1().Workflows("ns-b").Get(ctx, "my-cron-1", v1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "the CronWorkflow's own child is over the history limit and is deleted")
	_, err = cs.ArgoprojV1alpha1().Workflows("ns-b").Get(ctx, "unrelated", v1.GetOptions{})
	assert.False(t, apierrors.IsNotFound(err), "a Workflow that only shares its name with another namespace's Workflow is kept")

	synced, err := cs.ArgoprojV1alpha1().CronWorkflows("ns-b").Get(ctx, "my-cron", v1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, synced.Status.Active, "another namespace's running Workflow is not an active run")

	// concurrencyPolicy: Replace terminates whatever status.active lists, by name in the CronWorkflow's namespace.
	synced.Spec.ConcurrencyPolicy = v1alpha1.ReplaceConcurrent
	require.NoError(t, newCronWfOperationCtx(ctx, synced, cs, nil, nil, nil, nil).terminateOutstandingWorkflows(ctx))
	bystander, err := cs.ArgoprojV1alpha1().Workflows("ns-b").Get(ctx, "unrelated-running", v1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, bystander.Spec.Shutdown, "no Terminate is requested")
}
