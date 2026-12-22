package cron

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	testutil "github.com/argoproj/argo-workflows/v4/test/util"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// recordingGenericInformer serves a HandlerRecorder as its informer.
type recordingGenericInformer struct {
	informers.GenericInformer
	recorder *testutil.HandlerRecorder
}

func (r recordingGenericInformer) Informer() cache.SharedIndexInformer { return r.recorder }

// A delete the watch missed reaches the handler as a cache.DeletedFinalStateUnknown
// tombstone. It must still queue the CronWorkflow's key, so its schedule is removed.
func TestCronWorkflowTombstoneDeleteIsQueued(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	recorder := &testutil.HandlerRecorder{}
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer queue.ShutDown()
	cc := &Controller{
		cronWfInformer: recordingGenericInformer{recorder: recorder},
		cronWfQueue:    queue,
		logger:         logging.RequireLoggerFromContext(ctx),
	}
	require.NoError(t, cc.addCronWorkflowInformerHandler(ctx))
	require.Len(t, recorder.Handlers, 1)
	handler := recorder.Handlers[0]

	cronWf := func(name string, completed bool) *unstructured.Unstructured {
		un := &unstructured.Unstructured{}
		un.SetNamespace("argo")
		un.SetName(name)
		if completed {
			un.SetLabels(map[string]string{common.LabelKeyCronWorkflowCompleted: "true"})
		}
		return un
	}
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "argo/my-cron", Obj: cronWf("my-cron", false)})
	// Rejected by the filter, as for an ordinary delete.
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "argo/completed", Obj: cronWf("completed", true)})
	handler.OnDelete(cache.DeletedFinalStateUnknown{Key: "argo/no-last-state"})

	require.Equal(t, 1, queue.Len())
	key, _ := queue.Get()
	assert.Equal(t, "argo/my-cron", key)
}
