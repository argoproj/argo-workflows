package gccontroller

import (
	"container/heap"
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	runtimeutil "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	commonutil "github.com/argoproj/argo-workflows/v4/util"
	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

var ticker = time.NewTicker(50 * time.Millisecond)

type Controller struct {
	wfclientset      wfclientset.Interface
	wfInformer       cache.SharedIndexInformer
	workqueue        workqueue.TypedDelayingInterface[string]
	clock            clock.WithTickerAndDelayedExecution
	metrics          *metrics.Metrics
	orderedQueueLock sync.Mutex
	orderedQueue     map[wfv1.WorkflowPhase]Heap
	retentionPolicy  *config.RetentionPolicy
	retryPending     func(key string) bool
	log              logging.Logger
}

// pendingRetryRecheck is how long to keep a workflow that is due for deletion but has a Retry
// pending, before looking at it again.
const pendingRetryRecheck = time.Minute

// NewController returns a new workflow ttl controller. retryPending reports whether the workflow with
// the given namespace/name is completed only until a pending Retry is applied to it.
func NewController(ctx context.Context, wfClientset wfclientset.Interface, wfInformer cache.SharedIndexInformer, metrics *metrics.Metrics, retentionPolicy *config.RetentionPolicy, retryPending func(key string) bool) *Controller {
	ctx, log := logging.RequireLoggerFromContext(ctx).WithField("component", "gc_controller").InContext(ctx)
	orderedQueue := map[wfv1.WorkflowPhase]Heap{
		wfv1.WorkflowFailed:    NewHeap(),
		wfv1.WorkflowError:     NewHeap(),
		wfv1.WorkflowSucceeded: NewHeap(),
	}

	controller := &Controller{
		wfclientset:     wfClientset,
		wfInformer:      wfInformer,
		workqueue:       metrics.RateLimiterWithBusyWorkers(ctx, workqueue.DefaultTypedControllerRateLimiter[string](), "workflow_ttl_queue"),
		clock:           clock.RealClock{},
		metrics:         metrics,
		orderedQueue:    orderedQueue,
		retentionPolicy: retentionPolicy,
		retryPending:    retryPending,
		log:             log,
	}

	_, err := wfInformer.AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: func(obj any) bool {
			un, ok := obj.(*unstructured.Unstructured)
			return ok && common.IsDone(un)
		},
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				controller.enqueueWF(ctx, obj)
			},
			UpdateFunc: func(old, newObj any) {
				controller.enqueueWF(ctx, newObj)
			},
		},
	})
	if err != nil {
		log.WithError(err).Error(ctx, "Failed to add queue event handler")
		os.Exit(1)
	}

	_, err = wfInformer.AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: func(obj any) bool {
			un, ok := informerutil.Untombstone(obj).(*unstructured.Unstructured)
			return ok && common.IsDone(un)
		},
		Handler: cache.ResourceEventHandlerFuncs{
			UpdateFunc: func(old, newObj any) {
				controller.retentionEnqueue(ctx, newObj)
			},
			AddFunc: func(obj any) {
				controller.retentionEnqueue(ctx, obj)
			},
			// also called when a completed workflow is retried, as it no longer passes the filter
			DeleteFunc: controller.retentionDequeue,
		},
	})
	if err != nil {
		log.WithError(err).Error(ctx, "Failed to add retention event handler")
		os.Exit(1)
	}
	return controller
}

func (c *Controller) retentionEnqueue(ctx context.Context, obj any) {
	// No need to queue the workflow if the retention policy is not set
	if c.retentionPolicy == nil {
		return
	}

	un, ok := obj.(*unstructured.Unstructured)
	if !ok {
		c.log.WithField("obj", obj).Warn(ctx, "is not an unstructured")
		return
	}

	switch phase := wfv1.WorkflowPhase(un.GetLabels()[common.LabelKeyPhase]); phase {
	case wfv1.WorkflowSucceeded, wfv1.WorkflowFailed, wfv1.WorkflowError:
		c.orderedQueueLock.Lock()
		heap.Push(c.orderedQueue[phase], un)
		c.runGC(ctx, phase)
		c.orderedQueueLock.Unlock()
	}
}

// retentionDequeue stops counting a workflow towards the retention policy.
func (c *Controller) retentionDequeue(obj any) {
	key, _ := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	c.orderedQueueLock.Lock()
	defer c.orderedQueueLock.Unlock()
	for _, queue := range c.orderedQueue {
		queue.Remove(key)
	}
}

func (c *Controller) Run(ctx context.Context, workflowGCWorkers int) error {
	defer runtimeutil.HandleCrash()
	defer c.workqueue.ShutDown()
	defer ticker.Stop()

	stopCh := ctx.Done()
	c.log.WithField("workers", workflowGCWorkers).Info(ctx, "Starting workflow garbage collector controller")
	go c.wfInformer.Run(stopCh)
	if ok := cache.WaitForCacheSync(stopCh, c.wfInformer.HasSynced); !ok {
		return fmt.Errorf("failed to wait for caches to sync")
	}

	for range workflowGCWorkers {
		go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	}
	c.log.Info(ctx, "Started workflow garbage collection")
	<-stopCh
	c.log.Info(ctx, "Shutting workflow garbage collection")
	return nil
}

// runWorker is a long-running function that will continually call the
// processNextWorkItem function in order to read and process a message on the
// workqueue.
func (c *Controller) runWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

// retentionGC queues workflows for deletion based upon the retention policy.
func (c *Controller) runGC(ctx context.Context, phase wfv1.WorkflowPhase) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)
	var maxWorkflows int
	switch phase {
	case wfv1.WorkflowSucceeded:
		maxWorkflows = c.retentionPolicy.Completed
	case wfv1.WorkflowFailed:
		maxWorkflows = c.retentionPolicy.Failed
	case wfv1.WorkflowError:
		maxWorkflows = c.retentionPolicy.Errored
	default:
		return
	}

	for c.orderedQueue[phase].Len() > maxWorkflows {
		key, _ := cache.MetaNamespaceKeyFunc(heap.Pop(c.orderedQueue[phase]))
		c.log.WithFields(logging.Fields{"phase": phase, "key": key, "maxWorkflows": maxWorkflows}).Info(ctx, "Queueing workflow for delete due to max retention")
		c.workqueue.Add(key)
		<-ticker.C
	}
}

// processNextWorkItem will read a single work item off the workqueue and
// attempt to process it, by calling the syncHandler.
func (c *Controller) processNextWorkItem(ctx context.Context) bool {
	key, quit := c.workqueue.Get()
	if quit {
		return false
	}
	defer c.workqueue.Done(key)
	runtimeutil.HandleError(c.deleteWorkflow(ctx, key))

	return true
}

// enqueueWF conditionally queues a workflow to the ttl queue if it is within the deletion period
func (c *Controller) enqueueWF(ctx context.Context, obj any) {
	un, ok := obj.(*unstructured.Unstructured)
	if !ok {
		c.log.WithField("obj", obj).Warn(ctx, "is not an unstructured")
		return
	}

	wf, err := util.FromUnstructured(un)
	if err != nil {
		c.log.WithField("obj", obj).WithError(err).Warn(ctx, "Failed to unmarshal workflow object")
		return
	}
	remaining, ok := c.expiresIn(wf)
	if !ok {
		return
	}
	// if we try and delete in the next second, it is almost certain that the informer is out of sync. Because we
	// double-check that sees if the workflow in the informer is already deleted and we'll make 2 API requests when
	// one is enough.
	// Additionally, this allows enough time to make sure the double checking that the workflow is actually expired
	// truly works.
	addAfter := remaining + time.Second
	key, _ := cache.MetaNamespaceKeyFunc(obj)
	c.log.WithFields(logging.Fields{"phase": wf.Status.Phase, "workflow": key, "addAfter": addAfter.Truncate(time.Second)}).Info(ctx, "Queueing workflow for delete due to TTL")
	c.workqueue.AddAfter(key, addAfter)
}

func (c *Controller) deleteWorkflow(ctx context.Context, key string) error {
	// It should be impossible for a workflow to have been queue without a valid key.
	namespace, name, _ := cache.SplitMetaNamespaceKey(key)

	// Double check that this workflow is still completed. If it were retried, it may be running again (c.f. https://github.com/argoproj/argo-workflows/issues/12636)
	obj, exists, err := c.wfInformer.GetStore().GetByKey(key)
	if err != nil {
		// Not existing shouldn't actually return error, but this is not a failure
		//nolint: nilerr
		return nil
	}
	options := metav1.DeleteOptions{PropagationPolicy: commonutil.GetDeletePropagation()}
	if exists {
		un, ok := obj.(*unstructured.Unstructured)
		if ok && !common.IsDone(un) {
			c.log.WithField("workflow", key).Info(ctx, "Workflow is not completed due to a retry operation, ignore deletion")
			return nil
		}
		if ok {
			// a Retry may have been applied since, which the informer has yet to see
			options.Preconditions = &metav1.Preconditions{UID: new(un.GetUID()), ResourceVersion: new(un.GetResourceVersion())}
		}
	}

	if c.retryPending != nil && c.retryPending(key) {
		c.log.WithField("workflow", key).Info(ctx, "Workflow is about to be retried, delaying its deletion")
		c.workqueue.AddAfter(key, pendingRetryRecheck)
		return nil
	}

	// Any workflow that was queued must need deleting, therefore we do not check the expiry again.
	c.log.WithField("workflow", key).Info(ctx, "Deleting garbage collected workflow")
	err = c.wfclientset.ArgoprojV1alpha1().Workflows(namespace).Delete(ctx, name, options)
	if apierr.IsConflict(err) {
		c.log.WithField("workflow", key).Info(ctx, "Workflow has changed, checking again whether to delete it")
		c.workqueue.AddAfter(key, time.Second)
		return nil
	}
	if err != nil {
		if !apierr.IsNotFound(err) {
			return err
		}
		c.log.WithField("workflow", key).Info(ctx, "Workflow already deleted")
	} else {
		c.log.WithField("workflow", key).Info(ctx, "Successful request to be deleted")
	}
	return nil
}

// expiresIn - seconds from now the workflow expires in, maybe <= 0
// ok - if the workflow has a TTL
func (c *Controller) expiresIn(wf *wfv1.Workflow) (expiresIn time.Duration, ok bool) {
	ttl, ok := ttl(wf)
	if !ok {
		return 0, false
	}
	expiresAt := wf.Status.FinishedAt.Add(ttl)
	return expiresAt.Sub(c.clock.Now()), true
}

// ttl - the workflow's TTL
// ok - if the workflow has a TTL
func ttl(wf *wfv1.Workflow) (ttl time.Duration, ok bool) {
	ttlStrategy := wf.GetTTLStrategy()
	if ttlStrategy != nil {
		switch {
		case wf.Status.Failed() && ttlStrategy.SecondsAfterFailure != nil:
			return time.Duration(*ttlStrategy.SecondsAfterFailure) * time.Second, true
		case wf.Status.Successful() && ttlStrategy.SecondsAfterSuccess != nil:
			return time.Duration(*ttlStrategy.SecondsAfterSuccess) * time.Second, true
		case wf.Status.Phase.Completed() && ttlStrategy.SecondsAfterCompletion != nil:
			return time.Duration(*ttlStrategy.SecondsAfterCompletion) * time.Second, true
		}
	}
	return 0, false
}
