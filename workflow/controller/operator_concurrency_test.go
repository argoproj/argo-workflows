package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	argoErr "github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/sync"
)

const configMap = "@testdata/operator_concurrency/semaphore-configmap.yaml"

const wfWithSemaphore = "@testdata/operator_concurrency/wf-with-semaphore.yaml"

const ScriptWfWithSemaphore = "@testdata/operator_concurrency/script-wf-with-semaphore.yaml"

const ScriptWfWithSemaphoreDifferentNamespace = "@testdata/operator_concurrency/script-wf-with-semaphore-different-namespace.yaml"

const ResourceWfWithSemaphore = "@testdata/operator_concurrency/resource-wf-with-semaphore.yaml"

var workflowExistenceFunc = func(key string) bool {
	return true
}

func getSyncLimitFunc(_ context.Context, kube kubernetes.Interface) sync.GetSyncLimit {
	syncLimitConfig := func(ctx context.Context, lockName string) (int, error) {
		items := strings.Split(lockName, "/")
		if len(items) < 4 {
			return 0, argoErr.New(argoErr.CodeBadRequest, "Invalid Config Map Key")
		}

		configMap, err := kube.CoreV1().ConfigMaps(items[0]).Get(ctx, items[2], metav1.GetOptions{})
		if err != nil {
			return 0, err
		}

		value, found := configMap.Data[items[3]]

		if !found {
			return 0, argoErr.New(argoErr.CodeBadRequest, "Invalid Sync configuration Key")
		}
		return strconv.Atoi(value)
	}
	return syncLimitConfig
}

func TestSemaphoreTmplLevel(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	var cm apiv1.ConfigMap
	wfv1.MustUnmarshal(configMap, &cm)
	_, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Run("TmplLevelAcquireAndRelease", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithSemaphore)
		wf.Name = "one"
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := newWorkflowOperationCtx(ctx, wf, controller)

		// acquired the lock
		woc.operate(ctx)
		assert.NotNil(t, woc.wf.Status.Synchronization)
		assert.NotNil(t, woc.wf.Status.Synchronization.Semaphore)
		assert.Len(t, woc.wf.Status.Synchronization.Semaphore.Holding, 1)

		for _, node := range woc.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}

		// Try to Acquire the lock, But lock is not available
		wfTwo := wf.DeepCopy()
		wfTwo.Name = "two"
		wfTwo, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wfTwo, metav1.CreateOptions{})
		require.NoError(t, err)
		wocTwo := newWorkflowOperationCtx(ctx, wfTwo, controller)
		// Try Acquire the lock
		wocTwo.operate(ctx)

		// Check Node status
		_, err = wocTwo.podReconciliation(ctx)
		require.NoError(t, err)
		for _, node := range wocTwo.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}

		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodFailed)

		// Release the lock
		woc = operate(ctx, woc.wf, controller)
		assert.Nil(t, woc.wf.Status.Synchronization)

		// Try to acquired the lock
		wocTwo = operate(ctx, wocTwo.wf, controller)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization.Semaphore)
		assert.Len(t, wocTwo.wf.Status.Synchronization.Semaphore.Holding, 1)
	})
}

func TestSemaphoreScriptTmplLevel(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	var cm apiv1.ConfigMap
	wfv1.MustUnmarshal(configMap, &cm)
	_, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Run("ScriptTmplLevelAcquireAndRelease", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(ScriptWfWithSemaphore)
		wf.Name = "one"
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := newWorkflowOperationCtx(ctx, wf, controller)

		// acquired the lock
		woc.operate(ctx)
		assert.NotNil(t, woc.wf.Status.Synchronization)
		assert.NotNil(t, woc.wf.Status.Synchronization.Semaphore)
		assert.Len(t, woc.wf.Status.Synchronization.Semaphore.Holding, 1)

		for _, node := range woc.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}

		// Try to Acquire the lock, But lock is not available
		wfTwo := wf.DeepCopy()
		wfTwo.Name = "two"
		wfTwo, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wfTwo, metav1.CreateOptions{})
		require.NoError(t, err)
		wocTwo := newWorkflowOperationCtx(ctx, wfTwo, controller)
		// Try Acquire the lock
		wocTwo.operate(ctx)

		// Check Node status
		_, err = wocTwo.podReconciliation(ctx)
		require.NoError(t, err)
		for _, node := range wocTwo.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}
		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodFailed)

		// Release the lock
		woc = operate(ctx, woc.wf, controller)
		assert.Nil(t, woc.wf.Status.Synchronization)

		// Try to acquired the lock
		wocTwo = operate(ctx, wocTwo.wf, controller)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization.Semaphore)
		assert.Len(t, wocTwo.wf.Status.Synchronization.Semaphore.Holding, 1)
	})
}

func TestSemaphoreScriptConfigMapInDifferentNamespace(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	var cm apiv1.ConfigMap
	wfv1.MustUnmarshal(configMap, &cm)
	_, err := controller.kubeclientset.CoreV1().ConfigMaps("other").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Run("ScriptTmplLevelAcquireAndRelease", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(ScriptWfWithSemaphoreDifferentNamespace)
		wf.Name = "one"
		wf.Namespace = "namespace-one"
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := newWorkflowOperationCtx(ctx, wf, controller)

		// acquired the lock
		woc.operate(ctx)
		assert.NotNil(t, woc.wf.Status.Synchronization)
		assert.NotNil(t, woc.wf.Status.Synchronization.Semaphore)
		assert.Len(t, woc.wf.Status.Synchronization.Semaphore.Holding, 1)

		for _, node := range woc.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}

		// Try to Acquire the lock, But lock is not available
		wfTwo := wf.DeepCopy()
		wfTwo.Name = "two"
		wfTwo.Namespace = "namespace-two"
		wfTwo, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wfTwo.Namespace).Create(ctx, wfTwo, metav1.CreateOptions{})
		require.NoError(t, err)
		wocTwo := newWorkflowOperationCtx(ctx, wfTwo, controller)
		// Try Acquire the lock
		wocTwo.operate(ctx)

		// Check Node status
		_, err = wocTwo.podReconciliation(ctx)
		require.NoError(t, err)
		for _, node := range wocTwo.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}
		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodFailed)

		// Release the lock
		woc = operate(ctx, woc.wf, controller)
		assert.Nil(t, woc.wf.Status.Synchronization)

		// Try to acquired the lock
		wocTwo = operate(ctx, wocTwo.wf, controller)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization.Semaphore)
		assert.Len(t, wocTwo.wf.Status.Synchronization.Semaphore.Holding, 1)
	})
}

func TestSemaphoreResourceTmplLevel(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	var cm apiv1.ConfigMap
	wfv1.MustUnmarshal(configMap, &cm)
	_, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Run("ResourceTmplLevelAcquireAndRelease", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(ResourceWfWithSemaphore)
		wf.Name = "one"
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := newWorkflowOperationCtx(ctx, wf, controller)

		// acquired the lock
		woc.operate(ctx)
		assert.NotNil(t, woc.wf.Status.Synchronization)
		assert.NotNil(t, woc.wf.Status.Synchronization.Semaphore)
		assert.Len(t, woc.wf.Status.Synchronization.Semaphore.Holding, 1)

		for _, node := range woc.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}

		// Try to Acquire the lock, But lock is not available
		wfTwo := wf.DeepCopy()
		wfTwo.Name = "two"
		wfTwo, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wfTwo, metav1.CreateOptions{})
		require.NoError(t, err)
		wocTwo := newWorkflowOperationCtx(ctx, wfTwo, controller)
		// Try Acquire the lock
		wocTwo.operate(ctx)

		// Check Node status
		_, err = wocTwo.podReconciliation(ctx)
		require.NoError(t, err)
		for _, node := range wocTwo.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}

		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodFailed)

		// Release the lock
		woc = operate(ctx, woc.wf, controller)
		assert.Nil(t, woc.wf.Status.Synchronization)

		// Try to acquired the lock
		wocTwo = operate(ctx, wocTwo.wf, controller)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization.Semaphore)
		assert.Len(t, wocTwo.wf.Status.Synchronization.Semaphore.Holding, 1)
	})
}

func TestSemaphoreWithOutConfigMap(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()

	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)

	t.Run("SemaphoreRefWithOutConfigMap", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithSemaphore)
		wf.Name = "one"
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		_, err = woc.podReconciliation(ctx)
		require.NoError(t, err)
		for _, node := range woc.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodePending, node.Phase)
		}
		// Acquire the lock
		woc.operate(ctx)
		assert.Nil(t, woc.wf.Status.Synchronization)
		for _, node := range woc.wf.Status.Nodes {
			assert.Equal(t, wfv1.NodeError, node.Phase)
		}
	})
}

const DAGWithMutex = "@testdata/operator_concurrency/dag-with-mutex.yaml"

func TestMutexInDAG(t *testing.T) {
	assert := assert.New(t)

	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	t.Run("MutexWithDAG", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(DAGWithMutex)
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := operate(ctx, wf, controller)
		for _, node := range woc.wf.Status.Nodes {
			if node.Name == "dag-mutex.A" {
				assert.Equal(wfv1.NodePending, node.Phase)
			}
		}
		assert.Equal(wfv1.WorkflowRunning, woc.wf.Status.Phase)
		makePodsPhase(ctx, woc, apiv1.PodSucceeded)

		woc1 := operate(ctx, woc.wf, controller)
		for _, node := range woc1.wf.Status.Nodes {
			if node.Name == "dag-mutex.B" {
				assert.Nil(node.SynchronizationStatus)
				assert.Equal(wfv1.NodePending, node.Phase)
			}
		}
	})
}

const DAGWithInterpolatedMutex = "@testdata/operator_concurrency/dag-with-interpolated-mutex.yaml"

func TestMutexInDAGWithInterpolation(t *testing.T) {
	assert := assert.New(t)

	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	t.Run("InterpolatedMutexWithDAG", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(DAGWithInterpolatedMutex)
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := operate(ctx, wf, controller)
		for _, node := range woc.wf.Status.Nodes {
			if node.Name == "dag-mutex.A" {
				assert.Equal(wfv1.NodePending, node.Phase)
			}
		}
		assert.Equal(wfv1.WorkflowRunning, woc.wf.Status.Phase)
		makePodsPhase(ctx, woc, apiv1.PodSucceeded)

		woc1 := operate(ctx, woc.wf, controller)
		for _, node := range woc1.wf.Status.Nodes {
			assert.NotEqual(wfv1.NodeError, node.Phase)
			if node.Name == "dag-mutex.B" {
				assert.Nil(node.SynchronizationStatus)
				assert.Equal(wfv1.NodePending, node.Phase)
			}
		}
	})
}

const RetryWfWithSemaphore = "@testdata/operator_concurrency/retry-wf-with-semaphore.yaml"

func TestSynchronizationWithRetry(t *testing.T) {
	assert := assert.New(t)
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	var cm apiv1.ConfigMap
	wfv1.MustUnmarshal(configMap, &cm)
	_, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Run("WorkflowWithRetry", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(RetryWfWithSemaphore)
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := operate(ctx, wf, controller)
		for _, node := range woc.wf.Status.Nodes {
			if node.Name == "hello1" {
				assert.Equal(wfv1.NodePending, node.Phase)
			}
		}

		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodSucceeded)

		// Release the lock from hello1
		woc = operate(ctx, woc.wf, controller)
		for _, node := range woc.wf.Status.Nodes {
			if node.Name == "hello1" {
				assert.Equal(wfv1.NodeSucceeded, node.Phase)
			}
			if node.Name == "hello2" {
				assert.Equal(wfv1.NodePending, node.Phase)
			}
		}
		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodSucceeded)

		// Release the lock  from hello2
		woc = operate(ctx, woc.wf, controller)
		// Nobody is waiting for the lock
		assert.Nil(woc.wf.Status.Synchronization)
	})
}

const StepWithSync = "@testdata/operator_concurrency/step-with-sync.yaml"

const StepWithSyncStatus = "@testdata/operator_concurrency/step-with-sync-status.yaml"

func TestSynchronizationWithStep(t *testing.T) {
	assert := assert.New(t)
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	var cm apiv1.ConfigMap
	wfv1.MustUnmarshal(configMap, &cm)
	_, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Run("StepWithSychronization", func(t *testing.T) {
		// First workflow Acquire the lock
		wf := wfv1.MustUnmarshalWorkflow(StepWithSync)
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := operate(ctx, wf, controller)
		assert.NotNil(woc.wf.Status.Synchronization)
		assert.NotNil(woc.wf.Status.Synchronization.Semaphore)
		assert.Len(woc.wf.Status.Synchronization.Semaphore.Holding, 1)

		// Second workflow try to acquire the lock and wait for lock
		wf1 := wfv1.MustUnmarshalWorkflow(StepWithSync)
		wf1.Name = "step2"
		wf1, err = controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Create(ctx, wf1, metav1.CreateOptions{})
		require.NoError(t, err)
		woc1 := operate(ctx, wf1, controller)
		assert.NotNil(woc1.wf.Status.Synchronization)
		assert.NotNil(woc1.wf.Status.Synchronization.Semaphore)
		assert.Nil(woc1.wf.Status.Synchronization.Semaphore.Holding)
		assert.Len(woc1.wf.Status.Synchronization.Semaphore.Waiting, 1)

		// Finished all StepGroup in step
		wf = wfv1.MustUnmarshalWorkflow(StepWithSyncStatus)
		woc = operate(ctx, wf, controller)
		assert.Nil(woc.wf.Status.Synchronization)

		// Second workflow acquire the lock
		woc1 = operate(ctx, woc1.wf, controller)
		assert.NotNil(woc1.wf.Status.Synchronization)
		assert.NotNil(woc1.wf.Status.Synchronization.Semaphore)
		assert.NotNil(woc1.wf.Status.Synchronization.Semaphore.Holding)
		assert.Len(woc1.wf.Status.Synchronization.Semaphore.Holding, 1)
	})
}

const wfWithStepRetry = "@testdata/operator_concurrency/wf-with-step-retry.yaml"

func TestSynchronizationWithStepRetry(t *testing.T) {
	assert := assert.New(t)
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)
	var cm apiv1.ConfigMap
	wfv1.MustUnmarshal(configMap, &cm)
	_, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Run("StepRetryWithSynchronization", func(t *testing.T) {
		// First workflow Acquire the lock
		wf := wfv1.MustUnmarshalWorkflow(wfWithStepRetry)
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := operate(ctx, wf, controller)
		for _, n := range woc.wf.Status.Nodes {
			if n.Name == "[0].step1(0)" {
				assert.Equal(wfv1.NodePending, n.Phase)
			}
		}
		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodRunning)

		woc.operate(ctx)
		for _, n := range woc.wf.Status.Nodes {
			if n.Name == "[0].step1(0)" {
				assert.Equal(wfv1.NodeRunning, n.Phase)
			}
		}
		makePodsPhase(ctx, woc, apiv1.PodFailed)
		woc.operate(ctx)
		for _, n := range woc.wf.Status.Nodes {
			if n.Name == "[0].step1(0)" {
				assert.Equal(wfv1.NodeFailed, n.Phase)
			}
			if n.Name == "[0].step1(1)" {
				assert.Equal(wfv1.NodePending, n.Phase)
			}
		}
	})
}

const pendingWfWithShutdownStrategy = "@testdata/operator_concurrency/pending-wf-with-shutdown-strategy.yaml"

func TestSynchronizationForPendingShuttingdownWfs(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)

	t.Run("PendingShuttingdownTerminatingWf", func(t *testing.T) {
		// Create and acquire the lock for the first workflow
		wf := wfv1.MustUnmarshalWorkflow(pendingWfWithShutdownStrategy)
		wf.Name = "one-terminating"
		wf.Spec.Synchronization.Mutexes[0].Name = "terminating-test"
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := operate(ctx, wf, controller)
		assert.NotNil(t, woc.wf.Status.Synchronization)
		assert.NotNil(t, woc.wf.Status.Synchronization.Mutex)
		assert.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1)

		// Create the second workflow and try to acquire the lock, which should not be available.
		wfTwo := wf.DeepCopy()
		wfTwo.Name = "two-terminating"
		wfTwo, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wfTwo, metav1.CreateOptions{})
		require.NoError(t, err)
		// This workflow should be pending since the first workflow still holds the lock.
		wocTwo := operate(ctx, wfTwo, controller)
		assert.Equal(t, wfv1.WorkflowPending, wocTwo.wf.Status.Phase)

		// Shutdown the second workflow that's pending.
		patchObj := map[string]any{
			"spec": map[string]any{
				"shutdown": wfv1.ShutdownStrategyTerminate,
			},
		}
		patch, err := json.Marshal(patchObj)
		require.NoError(t, err)
		wfTwo, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Patch(ctx, wfTwo.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		require.NoError(t, err)

		// The pending workflow that's being shutdown should have failed and released the lock.
		wocTwo = operate(ctx, wfTwo, controller)
		assert.Equal(t, wfv1.WorkflowFailed, wocTwo.wf.Status.Phase)
		assert.Equal(t, "Stopped with strategy 'Terminate'", wocTwo.wf.Status.Message)
		assert.Nil(t, wocTwo.wf.Status.Synchronization)
		// The workflow never ran, so no nodes should have been created for it.
		assert.Empty(t, wocTwo.wf.Status.Nodes)

		// Release the lock from the first workflow.
		woc.wf.Status.Phase = wfv1.WorkflowSucceeded
		woc.operate(ctx)
		assert.Nil(t, woc.wf.Status.Synchronization)

		// The terminated workflow must also have been removed from the lock's
		// waiting queue, so a new workflow acquires the lock immediately.
		wfThree := wf.DeepCopy()
		wfThree.Name = "three-terminating"
		wfThree, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wfThree, metav1.CreateOptions{})
		require.NoError(t, err)
		wocThree := operate(ctx, wfThree, controller)
		assert.Equal(t, wfv1.WorkflowRunning, wocThree.wf.Status.Phase)
		require.NotNil(t, wocThree.wf.Status.Synchronization)
		require.NotNil(t, wocThree.wf.Status.Synchronization.Mutex)
		assert.Len(t, wocThree.wf.Status.Synchronization.Mutex.Holding, 1)
	})

	t.Run("PendingShuttingdownStoppingWf", func(t *testing.T) {
		if githubActions, ok := os.LookupEnv(`GITHUB_ACTIONS`); ok && githubActions == "true" {
			t.Skip("This test regularly fails in Github Actions CI")
		}
		// Create and acquire the lock for the first workflow
		wf := wfv1.MustUnmarshalWorkflow(pendingWfWithShutdownStrategy)
		wf.Name = "one-stopping"
		wf.Spec.Synchronization.Mutexes[0].Name = "stopping-test"
		wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := operate(ctx, wf, controller)
		assert.NotNil(t, woc.wf.Status.Synchronization)
		assert.NotNil(t, woc.wf.Status.Synchronization.Mutex)
		assert.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1)

		// Create the second workflow and try to acquire the lock, which should not be available.
		wfTwo := wf.DeepCopy()
		wfTwo.Name = "two-stopping"
		wfTwo, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wfTwo, metav1.CreateOptions{})
		require.NoError(t, err)
		// This workflow should be pending since the first workflow still holds the lock.
		wocTwo := operate(ctx, wfTwo, controller)
		assert.Equal(t, wfv1.WorkflowPending, wocTwo.wf.Status.Phase)

		// Shutdown the second workflow that's pending.
		patchObj := map[string]any{
			"spec": map[string]any{
				"shutdown": wfv1.ShutdownStrategyStop,
			},
		}
		patch, err := json.Marshal(patchObj)
		require.NoError(t, err)
		wfTwo, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Patch(ctx, wfTwo.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		require.NoError(t, err)

		// The pending workflow that's being shutdown should still be pending and waiting to acquire the lock.
		wocTwo = operate(ctx, wfTwo, controller)
		assert.Equal(t, wfv1.WorkflowPending, wocTwo.execWf.Status.Phase)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization)
		assert.NotNil(t, wocTwo.wf.Status.Synchronization.Mutex)
		assert.Len(t, wocTwo.wf.Status.Synchronization.Mutex.Waiting, 1)

		// Mark the first workflow as succeeded
		woc.wf.Status.Phase = wfv1.WorkflowSucceeded
		woc.operate(ctx)
		assert.Nil(t, woc.wf.Status.Synchronization)
		// The pending workflow should now be running normally
		wocTwo.operate(ctx)
		assert.Equal(t, wfv1.WorkflowRunning, wocTwo.execWf.Status.Phase)
	})
}

func TestWorkflowMemoizationWithMutex(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/operator_concurrency/wf-memoization-with-mutex.yaml")
	wf.Name = "example-steps-simple-gas12"
	ctx := logging.TestContext(t.Context())
	_, woc := operateWorkflow(ctx, t, wf)

	holdingJobs := make(map[string]string)
	for _, node := range woc.wf.Status.Nodes {
		holdingJobs[fmt.Sprintf("%s/%s/%s", wf.Namespace, wf.Name, node.ID)] = node.DisplayName
	}

	// Check initial status: job-1 acquired the lock
	job1AcquiredLock := false
	if woc.wf.Status.Synchronization != nil && woc.wf.Status.Synchronization.Mutex != nil {
		for _, holding := range woc.wf.Status.Synchronization.Mutex.Holding {
			if holdingJobs[holding.Holder] == "job-1" {
				fmt.Println("acquired: ", holding.Holder)
				job1AcquiredLock = true
			}
		}
	}
	assert.True(t, job1AcquiredLock)

	// Make job-1's pod succeed
	makePodsPhase(ctx, woc, apiv1.PodSucceeded, func(pod *apiv1.Pod, _ *wfOperationCtx) {
		if pod.Name == "job-1" {
			pod.Status.Phase = apiv1.PodSucceeded
		}
	})
	woc.operate(ctx)

	// Check final status: both job-1 and job-2 succeeded, job-2 simply hit the cache
	for _, node := range woc.wf.Status.Nodes {
		switch node.DisplayName {
		case "job-1":
			assert.Equal(t, wfv1.NodeSucceeded, node.Phase)
			assert.False(t, node.MemoizationStatus.Hit)
		case "job-2":
			assert.Equal(t, wfv1.NodeSucceeded, node.Phase)
			assert.True(t, node.MemoizationStatus.Hit)
		}
	}
}

const bareWfWithTmplMutex = "@testdata/operator_concurrency/bare-wf-with-tmpl-mutex.yaml"

const stepsWfWithTmplMutex = "@testdata/operator_concurrency/steps-wf-with-tmpl-mutex.yaml"

const dagWfWithTmplMutex = "@testdata/operator_concurrency/dag-wf-with-tmpl-mutex.yaml"

// TestShutdownWaitingForTmplLevelLock ensures that shutting down a workflow
// whose node is still waiting to acquire a template-level synchronization lock
// fails that node immediately instead of silently ignoring the shutdown until
// the lock becomes available.
func TestShutdownWaitingForTmplLevelLock(t *testing.T) {
	tests := []struct {
		name       string
		waiterYAML string
		strategy   wfv1.ShutdownStrategy
	}{
		{"BareTerminate", bareWfWithTmplMutex, wfv1.ShutdownStrategyTerminate},
		{"StepsTerminate", stepsWfWithTmplMutex, wfv1.ShutdownStrategyTerminate},
		{"DAGTerminate", dagWfWithTmplMutex, wfv1.ShutdownStrategyTerminate},
		{"BareStop", bareWfWithTmplMutex, wfv1.ShutdownStrategyStop},
		{"StepsStop", stepsWfWithTmplMutex, wfv1.ShutdownStrategyStop},
		{"DAGStop", dagWfWithTmplMutex, wfv1.ShutdownStrategyStop},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx)
			defer cancel()
			controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
			}, workflowExistenceFunc, false)
			mutexName := "tmpl-shutdown-" + strings.ToLower(tt.name)

			// The holder acquires the mutex and keeps it for the duration of the test.
			holder := wfv1.MustUnmarshalWorkflow(bareWfWithTmplMutex)
			holder.Name = "holder-" + strings.ToLower(tt.name)
			holder.Spec.Templates[0].Synchronization.Mutexes[0].Name = mutexName
			holder, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(holder.Namespace).Create(ctx, holder, metav1.CreateOptions{})
			require.NoError(t, err)
			wocHolder := operate(ctx, holder, controller)
			require.NotNil(t, wocHolder.wf.Status.Synchronization)
			require.Len(t, wocHolder.wf.Status.Synchronization.Mutex.Holding, 1)

			// The waiter's node blocks waiting for the mutex.
			waiter := wfv1.MustUnmarshalWorkflow(tt.waiterYAML)
			waiter.Name = "waiter-" + strings.ToLower(tt.name)
			for i := range waiter.Spec.Templates {
				if waiter.Spec.Templates[i].Synchronization != nil {
					waiter.Spec.Templates[i].Synchronization.Mutexes[0].Name = mutexName
				}
			}
			waiter, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(waiter.Namespace).Create(ctx, waiter, metav1.CreateOptions{})
			require.NoError(t, err)
			wocWaiter := operate(ctx, waiter, controller)
			waitingNode := findWaitingSyncNode(wocWaiter.wf)
			require.NotNil(t, waitingNode, "expected a node waiting for the lock")
			require.Equal(t, wfv1.NodePending, waitingNode.Phase)

			// Shut the waiter down while it is still waiting for the lock.
			patch, err := json.Marshal(map[string]any{"spec": map[string]any{"shutdown": tt.strategy}})
			require.NoError(t, err)
			// Persist the waiter's status from the first operate before patching.
			wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(waiter.Namespace).Get(ctx, waiter.Name, metav1.GetOptions{})
			require.NoError(t, err)
			wf.Status = wocWaiter.wf.Status
			wf, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Update(ctx, wf, metav1.UpdateOptions{})
			require.NoError(t, err)
			wf, err = controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Patch(ctx, wf.Name, types.MergePatchType, patch, metav1.PatchOptions{})
			require.NoError(t, err)

			wocWaiter = operate(ctx, wf, controller)

			message := fmt.Sprintf("Stopped with strategy '%s'", tt.strategy)
			node := findWaitingSyncNodeByID(wocWaiter.wf, waitingNode.ID)
			require.NotNil(t, node)
			assert.Equal(t, wfv1.NodeFailed, node.Phase)
			assert.Equal(t, message, node.Message)
			// No node may be left behind unfulfilled: the shutdown must
			// propagate to the whole tree.
			for _, n := range wocWaiter.wf.Status.Nodes {
				assert.NotEqual(t, wfv1.NodePending, n.Phase, "node %s left pending after shutdown", n.Name)
			}
			assert.Equal(t, wfv1.WorkflowFailed, wocWaiter.wf.Status.Phase)
		})
	}
}

func findWaitingSyncNode(wf *wfv1.Workflow) *wfv1.NodeStatus {
	for _, node := range wf.Status.Nodes {
		if node.SynchronizationStatus != nil && node.SynchronizationStatus.Waiting != "" {
			return &node
		}
	}
	return nil
}

func findWaitingSyncNodeByID(wf *wfv1.Workflow, id string) *wfv1.NodeStatus {
	for _, node := range wf.Status.Nodes {
		if node.ID == id {
			return &node
		}
	}
	return nil
}

const dagWithSequenceMutex = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: dag-seq-mutex
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: client
        template: client
        withSequence:
          count: "3"
  - name: client
    synchronization:
      mutexes:
        - name: dag-seq-mutex-shared
    container:
      image: alpine:3.23
      command: [echo, hi]
`

// TestSynchronizationWithDAGWithSequence verifies that when a DAG task uses
// withSequence and each child holds the same mutex, the lock held by a completed
// child is released so the next child can acquire it.
func TestSynchronizationWithDAGWithSequence(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)

	wf := wfv1.MustUnmarshalWorkflow(dagWithSequenceMutex)
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := operate(ctx, wf, controller)

	// First child should be Pending (acquired the mutex). The other two should be
	// either created and Pending (waiting for the lock) or not yet expanded.
	require.NotNil(t, woc.wf.Status.Synchronization)
	require.NotNil(t, woc.wf.Status.Synchronization.Mutex)
	assert.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1, "exactly one child should be holding the mutex initially")

	// Complete client(0:0)'s pod.
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)

	// Re-operate. The lock held by client(0:0) must be released so client(1:0) can
	// acquire it. The bug we're fixing: the engine never releases sync locks for
	// fulfilled children of a withSequence task, so the mutex stays held forever.
	woc = operate(ctx, woc.wf, controller)

	// client(0:0) should be Succeeded, and the workflow status must no longer list
	// it as holding the mutex.
	displayToID := make(map[string]string)
	for _, node := range woc.wf.Status.Nodes {
		displayToID[node.DisplayName] = node.ID
	}
	firstID, ok := displayToID["client(0:0)"]
	require.True(t, ok, "client(0:0) node must exist")
	firstChild, err := woc.wf.Status.Nodes.Get(firstID)
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeSucceeded, firstChild.Phase)

	require.NotNil(t, woc.wf.Status.Synchronization)
	require.NotNil(t, woc.wf.Status.Synchronization.Mutex)
	wfPrefix := fmt.Sprintf("%s/%s/", woc.wf.Namespace, woc.wf.Name)
	holdingIDs := make(map[string]bool)
	for _, holding := range woc.wf.Status.Synchronization.Mutex.Holding {
		holdingIDs[strings.TrimPrefix(holding.Holder, wfPrefix)] = true
	}
	assert.False(t, holdingIDs[firstID],
		"completed client(0:0) must not still be recorded as holding the mutex")

	// And one of the waiting siblings must have acquired the freed lock.
	// converge iterates `results` (a map), so dispatch order between siblings is
	// non-deterministic — either client(1:1) or client(2:2) may grab the lock
	// first. Asserting one specific sibling is racy; assert that *some* waiter took it.
	nextHolderFound := false
	for _, name := range []string{"client(1:1)", "client(2:2)"} {
		id, ok := displayToID[name]
		if ok && holdingIDs[id] {
			nextHolderFound = true
			break
		}
	}
	assert.True(t, nextHolderFound,
		"a waiting sibling must hold the mutex after client(0:0) completes")
	require.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1,
		"exactly one sibling holds the mutex; the other still waits")
}

const dagWithItemsMutex = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: dag-items-mutex
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: client
        template: client
        arguments:
          parameters:
          - name: msg
            value: "{{item}}"
        withItems: ["a", "b", "c"]
  - name: client
    inputs:
      parameters:
      - name: msg
    synchronization:
      mutexes:
        - name: dag-items-mutex-shared
    container:
      image: alpine:3.23
      command: [echo, "{{inputs.parameters.msg}}"]
`

// TestSynchronizationWithDAGWithItems mirrors TestSynchronizationWithDAGWithSequence
// but uses withItems instead. Same per-item reconciliation path; different expansion source.
func TestSynchronizationWithDAGWithItems(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)

	wf := wfv1.MustUnmarshalWorkflow(dagWithItemsMutex)
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := operate(ctx, wf, controller)

	require.NotNil(t, woc.wf.Status.Synchronization)
	require.NotNil(t, woc.wf.Status.Synchronization.Mutex)
	assert.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1,
		"exactly one withItems child should hold the mutex initially")

	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	woc = operate(ctx, woc.wf, controller)

	displayToID := make(map[string]string)
	for _, node := range woc.wf.Status.Nodes {
		displayToID[node.DisplayName] = node.ID
	}
	firstID, ok := displayToID["client(0:a)"]
	require.True(t, ok, "client(0:a) node must exist")

	wfPrefix := fmt.Sprintf("%s/%s/", woc.wf.Namespace, woc.wf.Name)
	holdingIDs := make(map[string]bool)
	for _, holding := range woc.wf.Status.Synchronization.Mutex.Holding {
		holdingIDs[strings.TrimPrefix(holding.Holder, wfPrefix)] = true
	}
	assert.False(t, holdingIDs[firstID], "completed first child must not still be holding the mutex")

	// One of the waiting siblings must hold the freed lock. Dispatch order
	// between siblings is non-deterministic (converge iterates a map), so we
	// can't assume a specific child takes the lock — only that one of them does.
	require.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1)
	nextHolderFound := false
	for _, name := range []string{"client(1:b)", "client(2:c)"} {
		if id, ok := displayToID[name]; ok && holdingIDs[id] {
			nextHolderFound = true
			break
		}
	}
	assert.True(t, nextHolderFound, "a waiting withItems sibling must hold the freed mutex")
}

// TestSynchronizationWithDAGWithSequenceCompletesAll drives a withSequence to
// completion across multiple operate cycles, verifying that the lock is
// transferred from one child to the next on every release and that the
// workflow ultimately reaches Succeeded with no holders left.
func TestSynchronizationWithDAGWithSequenceCompletesAll(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)

	wf := wfv1.MustUnmarshalWorkflow(dagWithSequenceMutex)
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := operate(ctx, wf, controller)

	allChildren := map[string]bool{"client(0:0)": true, "client(1:1)": true, "client(2:2)": true}

	// Drive each child to completion in whatever order the engine picks them.
	// After each cycle, the previous holder must be Succeeded and a different
	// not-yet-completed sibling must hold the lock — until the last one.
	completed := map[string]bool{}
	for cycle := range 3 {
		holderName := mutexHolder(t, woc.wf)
		assert.True(t, allChildren[holderName],
			"holder must be one of the expanded children, got %q", holderName)
		assert.False(t, completed[holderName],
			"holder %q has already completed in a previous cycle", holderName)

		// Complete the current holder's pod.
		makePodsPhase(ctx, woc, apiv1.PodSucceeded)
		woc = operate(ctx, woc.wf, controller)

		// The just-completed holder must be Succeeded.
		for _, n := range woc.wf.Status.Nodes {
			if n.DisplayName == holderName {
				assert.Equal(t, wfv1.NodeSucceeded, n.Phase, "%q must be Succeeded", holderName)
				break
			}
		}
		completed[holderName] = true

		if cycle == 2 {
			// Last child done — no holders left.
			if woc.wf.Status.Synchronization != nil && woc.wf.Status.Synchronization.Mutex != nil {
				assert.Empty(t, woc.wf.Status.Synchronization.Mutex.Holding,
					"after the last child completes, no one should hold the mutex")
			}
			continue
		}
		// Otherwise a sibling that hasn't completed yet must now hold the lock.
		nextName := mutexHolder(t, woc.wf)
		assert.True(t, allChildren[nextName] && !completed[nextName],
			"new holder must be an uncompleted sibling, got %q", nextName)
	}
	assert.Len(t, completed, 3, "every child should have held and released the mutex exactly once")
}

const dagWithParamMutex = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: dag-param-mutex
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: source
        template: produce-list
      - name: client
        depends: source
        template: client
        arguments:
          parameters:
          - name: msg
            value: "{{item}}"
        withParam: "{{tasks.source.outputs.result}}"
  - name: produce-list
    script:
      image: alpine:3.23
      command: [sh, -c]
      source: |
        echo '["a","b","c"]'
  - name: client
    inputs:
      parameters:
      - name: msg
    synchronization:
      mutexes:
        - name: dag-param-mutex-shared
    container:
      image: alpine:3.23
      command: [echo, "{{inputs.parameters.msg}}"]
`

// TestSynchronizationWithDAGWithParam covers the third expansion mechanism
// (withParam, where the item set comes from an upstream task's output rather
// than a literal list or count). The per-item path must work the same way.
func TestSynchronizationWithDAGWithParam(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)

	wf := wfv1.MustUnmarshalWorkflow(dagWithParamMutex)
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := operate(ctx, wf, controller)

	// Drive the source task to Succeeded with a JSON-array output so that
	// withParam can resolve. The output comes back via the task-result path,
	// so we mark both pod phase and the task result manually.
	resultStr := `["a","b","c"]`
	makePodsPhase(ctx, woc, apiv1.PodSucceeded, withOutputs(ctx, wfv1.Outputs{Result: &resultStr}))
	woc = operate(ctx, woc.wf, controller)

	// At this point the children should be expanded and one of them holding the mutex.
	require.NotNil(t, woc.wf.Status.Synchronization)
	require.NotNil(t, woc.wf.Status.Synchronization.Mutex)
	assert.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1,
		"a single withParam child should hold the mutex; siblings wait")

	// Complete the lock-holding pod and reoperate. The lock must transfer.
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	woc = operate(ctx, woc.wf, controller)

	require.NotNil(t, woc.wf.Status.Synchronization)
	require.NotNil(t, woc.wf.Status.Synchronization.Mutex)
	require.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1,
		"after the first child finishes, the next withParam child must take the lock")
}

const stepsWithSequenceMutex = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: steps-seq-mutex
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: client
        template: client
        withSequence:
          count: "3"
  - name: client
    synchronization:
      mutexes:
        - name: steps-seq-mutex-shared
    container:
      image: alpine:3.23
      command: [echo, hi]
`

// TestSynchronizationWithStepsWithSequence verifies the per-item path also
// works under a Steps template (different boundary naming: "[0].client" vs
// the DAG "client").
func TestSynchronizationWithStepsWithSequence(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)

	wf := wfv1.MustUnmarshalWorkflow(stepsWithSequenceMutex)
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := operate(ctx, wf, controller)

	require.NotNil(t, woc.wf.Status.Synchronization)
	require.NotNil(t, woc.wf.Status.Synchronization.Mutex)
	require.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1,
		"one Steps withSequence child should hold the mutex initially")

	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	woc = operate(ctx, woc.wf, controller)

	require.NotNil(t, woc.wf.Status.Synchronization)
	require.NotNil(t, woc.wf.Status.Synchronization.Mutex)
	require.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1,
		"the freed Steps mutex must be picked up by the next sibling")
}

const dagSequenceMutexFailFirstChild = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: dag-seq-fail-first
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: client
        template: client
        withSequence:
          count: "3"
  - name: client
    synchronization:
      mutexes:
        - name: dag-seq-fail-first-shared
    container:
      image: alpine:3.23
      command: [echo, hi]
`

// TestSynchronizationFailedFirstChildReleasesLock guards against a regression
// where a Failed child wouldn't release the mutex (the lock is released in
// assessNodeStatus regardless of phase, but the TaskGroup dispatch must not
// re-run the failed item while still letting its siblings progress).
func TestSynchronizationFailedFirstChildReleasesLock(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.syncManager, _ = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, nil, getSyncLimitFunc(ctx, controller.kubeclientset), func(key string) {
	}, workflowExistenceFunc, false)

	wf := wfv1.MustUnmarshalWorkflow(dagSequenceMutexFailFirstChild)
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := operate(ctx, wf, controller)

	// First child holds the lock.
	require.NotNil(t, woc.wf.Status.Synchronization)
	require.NotNil(t, woc.wf.Status.Synchronization.Mutex)
	require.Len(t, woc.wf.Status.Synchronization.Mutex.Holding, 1)

	// Mark the holder's pod as Failed. assessNodeStatus must release the lock.
	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = operate(ctx, woc.wf, controller)

	// Find the failed child and confirm it's terminal AND not still a holder.
	var firstID string
	for _, n := range woc.wf.Status.Nodes {
		if n.DisplayName == "client(0:0)" {
			firstID = n.ID
			assert.True(t, n.Phase.FailedOrError(), "client(0:0) must be terminal Failed/Error")
			break
		}
	}
	require.NotEmpty(t, firstID)

	wfPrefix := fmt.Sprintf("%s/%s/", woc.wf.Namespace, woc.wf.Name)
	holdingIDs := make(map[string]bool)
	if woc.wf.Status.Synchronization != nil && woc.wf.Status.Synchronization.Mutex != nil {
		for _, h := range woc.wf.Status.Synchronization.Mutex.Holding {
			holdingIDs[strings.TrimPrefix(h.Holder, wfPrefix)] = true
		}
	}
	assert.False(t, holdingIDs[firstID], "failed child must not still be holding the mutex")

	// One of the next children must have acquired the freed lock.
	nextHolderFound := false
	for _, n := range woc.wf.Status.Nodes {
		if (n.DisplayName == "client(1:1)" || n.DisplayName == "client(2:2)") && holdingIDs[n.ID] {
			nextHolderFound = true
			break
		}
	}
	assert.True(t, nextHolderFound,
		"a sibling must have picked up the lock after the holder failed")
}

// TestMutexNodeKeepsItsMessageUntilTaskResult checks that a pod node holding
// a mutex, whose pod has failed but whose task result hasn't arrived yet,
// keeps the message its pod gave it while it waits: re-entering the node
// to check its lock it still holds mustn't clear how it ended.
func TestMutexNodeKeepsItsMessageUntilTaskResult(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: mutex-message
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    synchronization:
      mutexes:
      - name: test
    container:
      image: busybox
      command: [sh, -c, exit 1]
`)
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := operate(ctx, wf, controller)
	require.NotNil(t, woc.wf.Status.Synchronization, "the mutex is held")

	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.wf.Status.MarkTaskResultIncomplete(ctx, woc.wf.NodeID(wf.Name))
	woc.operate(ctx)
	node, err := woc.wf.Status.Nodes.Get(woc.wf.NodeID(wf.Name))
	require.NoError(t, err)
	require.Equal(t, wfv1.NodeFailed, node.Phase)
	require.False(t, node.Fulfilled(), "the node waits for its task result")
	assert.Equal(t, "Pod failed", node.Message)

	woc = operate(ctx, woc.wf, controller)
	node, err = woc.wf.Status.Nodes.Get(woc.wf.NodeID(wf.Name))
	require.NoError(t, err)
	assert.Equal(t, "Pod failed", node.Message, "still, on the next reconcile")
}

// opDaemons moves the daemon pods of r to daemons and its other pods to
// others, and reconciles.
func opDaemons(ctx context.Context, r *r4Run, daemons, others apiv1.PodPhase, with ...with) {
	r.t.Helper()
	setPodPhases(ctx, r.woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.TemplateName == "daemon" {
			return daemons
		}
		return others
	}, with...)
	r.op(ctx)
}

// neverCounted is what r4C65Counter returns for a counter without a value.
const neverCounted = -1

// assertDaemonsCounted checks the daemon_ready metric: want daemons, each
// counted once, when it became ready, and not again when it ended. want is
// neverCounted when none became ready.
func assertDaemonsCounted(t *testing.T, want float64) {
	t.Helper()
	assert.InDelta(t, want, r4C65Counter(t, "daemon_ready", "status", string(wfv1.NodeRunning)), 0.001)
	for _, ended := range []wfv1.NodePhase{wfv1.NodeSucceeded, wfv1.NodeFailed} {
		assert.InDelta(t, neverCounted, r4C65Counter(t, "daemon_ready", "status", string(ended)), 0.001, "counted again as %s", ended)
	}
}

// mutexHolder is the display name of the node that holds the only mutex of wf.
func mutexHolder(t *testing.T, wf *wfv1.Workflow) string {
	t.Helper()
	require.NotNil(t, wf.Status.Synchronization)
	require.NotNil(t, wf.Status.Synchronization.Mutex)
	require.Len(t, wf.Status.Synchronization.Mutex.Holding, 1, "exactly one node holds the mutex")
	return wf.Status.Nodes[path.Base(wf.Status.Synchronization.Mutex.Holding[0].Holder)].DisplayName
}

// retryDaemon is the retryStrategy that daemonManifest adds to a daemon.
const retryDaemon = "      retryStrategy: {limit: 2}\n"

// daemonManifest is the named manifest with extra added to its daemon template.
func daemonManifest(t *testing.T, name, extra string) string {
	t.Helper()
	manifest, err := os.ReadFile("testdata/operator_concurrency/" + name + ".yaml")
	require.NoError(t, err)
	before, after, found := strings.Cut(string(manifest), "      daemon: true\n")
	require.True(t, found)
	return before + "      daemon: true\n" + extra + after
}

const daemonDAGMutex = "@testdata/operator_concurrency/daemon-dag-mutex.yaml"

// TestDaemonReleasesLockWhenReady checks that a daemon keeps its lock until it
// is ready, then hands it to the next task and does not take it back, without
// running its exit hook.
func TestDaemonReleasesLockWhenReady(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("ready=%v", ready), func(t *testing.T) {
			ctx, r := r4StartLocked(t, daemonDAGMutex)
			require.Equal(t, "server", mutexHolder(t, r.woc.wf))
			for range 3 {
				opDaemons(ctx, r, apiv1.PodRunning, apiv1.PodRunning, func(pod *apiv1.Pod, _ *wfOperationCtx) {
					pod.Status.ContainerStatuses = []apiv1.ContainerStatus{{Name: "main", Ready: ready}}
				})
				server := mustNode(t, r.woc, "daemon-dag-mutex.server")
				assert.Equal(t, ready, server.IsDaemoned())
				if !ready {
					assert.Equal(t, "server", mutexHolder(t, r.woc.wf))
					assertDaemonsCounted(t, neverCounted)
					continue
				}
				assert.Equal(t, wfv1.NodeRunning, server.Phase)
				assert.Equal(t, "client", mutexHolder(t, r.woc.wf))
				assert.Empty(t, r4NodePhase(r.woc, "daemon-dag-mutex.server.onExit"), "the exit hook does not run while the daemon runs")
				assertDaemonsCounted(t, 1)
			}
		})
	}
}

// TestReadyDaemonReleasesHeldLock checks that a daemon that was ready before
// the reconcile started, and still holds its lock, releases it.
func TestReadyDaemonReleasesHeldLock(t *testing.T) {
	ctx, r := r4StartLocked(t, daemonDAGMutex)
	updateStoredNode(ctx, t, r.controller, r.woc.wf, mustNode(t, r.woc, "daemon-dag-mutex.server").ID, func(server *wfv1.NodeStatus) {
		server.Phase, server.Daemoned = wfv1.NodeRunning, new(true)
	})

	opDaemons(ctx, r, apiv1.PodRunning, apiv1.PodRunning)
	assert.Equal(t, "client", mutexHolder(t, r.woc.wf))
}

// TestReadyDaemonDoesNotQueueForLock checks that a ready daemon hands its lock
// to a waiting workflow without queueing for it again.
func TestReadyDaemonDoesNotQueueForLock(t *testing.T) {
	ctx, r := r4StartLocked(t, daemonDAGMutex)
	other := r.woc.wf.DeepCopy()
	other.Name, other.Status = "other", wfv1.WorkflowStatus{}
	other.Spec.Priority = new(int32(1)) // ahead of the daemon's own workflow
	acquire := func() bool {
		acquired, _, _, _, err := r.controller.syncManager.TryAcquire(ctx, other, "other-node", r.woc.wf.GetTemplateByName("daemon").Synchronization)
		require.NoError(t, err)
		return acquired
	}
	require.False(t, acquire(), "the daemon holds the lock until it is ready")

	opDaemons(ctx, r, apiv1.PodRunning, apiv1.PodRunning)
	server := mustNode(t, r.woc, "daemon-dag-mutex.server")
	assert.True(t, server.IsDaemoned())
	assert.Nil(t, server.SynchronizationStatus, "the daemon does not wait for the lock")
	assert.True(t, acquire())
}

// TestDaemonDiesBeforeItsResult checks that a daemon that dies before its task
// result is complete does not queue for its lock again and is not counted
// again, also when it had to wait for its lock or is memoized.
func TestDaemonDiesBeforeItsResult(t *testing.T) {
	t.Setenv("TRANSIENT_ERROR_PATTERN", "lock backend down")
	for name, tc := range map[string]struct {
		down  bool
		extra string
	}{
		"lock held":         {}, // for the second daemon
		"lock backend down": {down: true},
		"memoized":          {extra: "      memoize: {key: miss, cache: {configMap: {name: cache}}}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			down := tc.down
			ctx, r := r4StartLocked(t, daemonManifest(t, "daemon-dag-semaphore", tc.extra), func(_ context.Context, controller *WorkflowController) {
				controller.kubeclientset.(*fake.Clientset).PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
					return down, nil, errors.New("lock backend down")
				})
			})
			down = false
			daemons := []string{"daemon-dag-semaphore.first", "daemon-dag-semaphore.second"}
			for _, daemon := range daemons {
				injectPlaceholderTaskResult(ctx, t, r.woc, r.woc.wf.NodeID(daemon))
			}
			for range 4 {
				opDaemons(ctx, r, apiv1.PodRunning, apiv1.PodRunning)
			}
			assertDaemonsCounted(t, 2)

			opDaemons(ctx, r, apiv1.PodFailed, apiv1.PodRunning)
			for _, daemon := range daemons {
				node := mustNode(t, r.woc, daemon)
				assert.Equal(t, wfv1.NodeFailed, node.Phase)
				assert.Equal(t, "Pod failed", node.Message)
				assert.Nil(t, node.SynchronizationStatus, "the dead daemon does not wait for the lock")
				r4CompleteTaskResult(ctx, t, r.woc, daemon)
			}
			opDaemons(ctx, r, apiv1.PodFailed, apiv1.PodRunning)
			assertDaemonsCounted(t, 2)
		})
	}
}

// TestRetriedDaemonNeedsLockAgain checks that the next attempt of a daemon
// that died after it became ready waits for the lock, then starts.
func TestRetriedDaemonNeedsLockAgain(t *testing.T) {
	ctx, r := r4StartLocked(t, daemonManifest(t, "daemon-dag-mutex", retryDaemon))
	for range 2 {
		opDaemons(ctx, r, apiv1.PodRunning, apiv1.PodRunning)
	}
	require.Equal(t, "client", mutexHolder(t, r.woc.wf))

	for range 2 {
		opDaemons(ctx, r, apiv1.PodFailed, apiv1.PodRunning)
	}
	assert.Equal(t, "client", mutexHolder(t, r.woc.wf))
	server := mustNode(t, r.woc, "daemon-dag-mutex.server")
	require.NotNil(t, server.SynchronizationStatus)
	assert.NotEmpty(t, server.SynchronizationStatus.Waiting)
	assert.Empty(t, r4NodePhase(r.woc, "daemon-dag-mutex.server(1)"), "the next attempt waits for the lock")

	opDaemons(ctx, r, apiv1.PodFailed, apiv1.PodSucceeded)
	assert.Equal(t, "server", mutexHolder(t, r.woc.wf))
	assert.Equal(t, wfv1.NodePending, r4NodePhase(r.woc, "daemon-dag-mutex.server(1)"))

	opDaemons(ctx, r, apiv1.PodRunning, apiv1.PodSucceeded)
	assert.InDelta(t, 2, r4C65Counter(t, "daemon_ready", "status", string(wfv1.NodeRunning)), 0.001, "each attempt that became ready")
	assert.InDelta(t, 1, r4C65Counter(t, "daemon_ready", "status", string(wfv1.NodeFailed)), 0.001, "the attempt that died")
}

// TestLockedDaemonsComplete checks that workflows whose later steps need a
// daemon's lock complete, and count each daemon once.
func TestLockedDaemonsComplete(t *testing.T) {
	for name, daemons := range map[string]float64{
		"daemon-dag-mutex":       1,
		"daemon-steps-semaphore": 2, // the items of one step
		"daemon-nested-mutex":    2, // one in each use of the nested template
	} {
		for suffix, extra := range map[string]string{"": "", "-retry": retryDaemon} {
			t.Run(name+suffix, func(t *testing.T) {
				ctx, r := r4StartLocked(t, daemonManifest(t, name, extra))
				for i := 0; i < 10 && !r.woc.wf.Status.Fulfilled(); i++ {
					opDaemons(ctx, r, apiv1.PodRunning, apiv1.PodSucceeded)
				}
				assert.Equal(t, wfv1.WorkflowSucceeded, r.woc.wf.Status.Phase)
				assertDaemonsCounted(t, daemons)
			})
		}
	}
}
