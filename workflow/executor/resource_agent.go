package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	runtimeutil "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"

	argoerrors "github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	workflow "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/typed/workflow/v1alpha1"
	argoerr "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// resourceTaskSource yields the resource tasks fed to it, each node once,
// to every resource worker's harness.
type resourceTaskSource struct {
	tasks      chan Task
	paths      TaskPaths
	considered sync.Map
}

var _ TaskSource = &resourceTaskSource{}

func (s *resourceTaskSource) Next(ctx context.Context) (Task, bool, error) {
	for {
		select {
		case <-ctx.Done():
			return Task{}, false, nil
		case task, ok := <-s.tasks:
			if !ok {
				return Task{}, false, nil
			}
			if _, seen := s.considered.LoadOrStore(task.Config.NodeID, true); seen {
				continue
			}
			return task, true, nil
		}
	}
}

// feed sends the task set's resource tasks to the workers, until ctx ends.
func (s *resourceTaskSource) feed(ctx context.Context, workflowName string, workflowUID types.UID, taskSet *wfv1.WorkflowTaskSet) {
	for nodeID, tmpl := range taskSet.Spec.Tasks {
		if tmpl.Resource == nil {
			continue
		}
		paths, err := s.paths.ResourceTask(nodeID)
		if err != nil {
			logging.RequireLoggerFromContext(ctx).WithField("nodeID", nodeID).WithError(err).Error(ctx, "Resource task has no paths")
			continue
		}
		task := Task{
			Config: TaskConfig{WorkflowName: workflowName, WorkflowUID: workflowUID, NodeID: nodeID, Template: tmpl},
			Paths:  paths,
		}
		select {
		case <-ctx.Done():
			return
		case s.tasks <- task:
		}
	}
}

// resourceSink sends a task's result to the patch worker, which writes it
// to the task set's status with the other tasks' results.
type resourceSink struct {
	nodeID    string
	responses chan<- response
}

var _ ResultSink = resourceSink{}

func (resourceSink) Start(context.Context) error { return nil }

func (s resourceSink) Report(ctx context.Context, r wfv1.NodeResult) error {
	if r.Phase == "" {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case s.responses <- response{NodeID: s.nodeID, Result: &r}:
		return nil
	}
}

func (s resourceSink) Send(ctx context.Context, r wfv1.NodeResult) error {
	return s.Report(ctx, r)
}

func (resourceSink) Progress(context.Context, wfv1.Progress) error { return nil }

func (s resourceSink) Fail(ctx context.Context, err error) {
	_ = s.Report(ctx, wfv1.NodeResult{Phase: wfv1.NodeError, Message: fmt.Sprintf("error processing task: %s", err)})
}

func (resourceSink) Finalize(context.Context) error { return nil }

type informerKey struct {
	gvr       schema.GroupVersionResource
	namespace string
}

type resourceKey struct {
	informerKey
	name string
}

// resourceState is what an informer last saw of a resource.
type resourceState struct {
	obj     *unstructured.Unstructured
	deleted bool
}

type observation struct {
	key   resourceKey
	state resourceState
}

// expectedResource is a task whose resource is yet to meet a condition.
type expectedResource struct {
	template    *wfv1.Template
	successReqs labels.Requirements
	failReqs    labels.Requirements
}

// resourceWatch watches the resources the tasks claim, with one informer
// per resource type and namespace that outlives the task that started it.
// An informer handler sends what it saw of a resource on outputs.
type resourceWatch struct {
	client      dynamic.Interface
	workflowUID string
	stop        <-chan struct{}
	outputs     chan observation
	mu          sync.Mutex
	informers   map[informerKey]cache.SharedIndexInformer
	expectedMu  sync.Mutex
	// expected holds, per resource, the nodes that wait for its result.
	expected map[resourceKey]map[string]expectedResource
}

func newResourceWatch(client dynamic.Interface, workflowUID string) *resourceWatch {
	return &resourceWatch{
		client:      client,
		workflowUID: workflowUID,
		outputs:     make(chan observation),
		informers:   map[informerKey]cache.SharedIndexInformer{},
		expected:    map[resourceKey]map[string]expectedResource{},
	}
}

func (w *resourceWatch) labelKey() string {
	return common.LabelKeyAgentResourcePrefix + w.workflowUID
}

// expect registers the node as waiting for the resource's result.
func (w *resourceWatch) expect(nodeID string, key resourceKey, tmpl *wfv1.Template) error {
	successReqs, err := parseResourceCondition("success", tmpl.Resource.SuccessCondition)
	if err != nil {
		return err
	}
	failReqs, err := parseResourceCondition("fail", tmpl.Resource.FailureCondition)
	if err != nil {
		return err
	}
	w.expectedMu.Lock()
	defer w.expectedMu.Unlock()
	if w.expected[key] == nil {
		w.expected[key] = map[string]expectedResource{}
	}
	w.expected[key][nodeID] = expectedResource{template: tmpl, successReqs: successReqs, failReqs: failReqs}
	return nil
}

func parseResourceCondition(kind, condition string) (labels.Requirements, error) {
	if condition == "" {
		return nil, nil
	}
	selector, err := labels.Parse(condition)
	if err != nil {
		return nil, argoerrors.Errorf(argoerrors.CodeBadRequest, "%s condition '%s' failed to parse: %v", kind, condition, err)
	}
	reqs, _ := selector.Requirements()
	return reqs, nil
}

// claim labels the resource as one the workflow watches, so that the informers list it.
func (w *resourceWatch) claim(ctx context.Context, key resourceKey) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"labels": map[string]string{w.labelKey(): "true"},
	}})
	if err != nil {
		return err
	}
	_, err = w.client.Resource(key.gvr).Namespace(key.namespace).Patch(ctx, key.name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// ensure runs an informer for the resource type in the namespace, unless
// one runs already, and waits for its first list.
func (w *resourceWatch) ensure(ctx context.Context, key informerKey) (cache.SharedIndexInformer, error) {
	informer, err := w.informer(key)
	if err != nil {
		return nil, err
	}
	return informer, w.waitSynced(ctx, key.gvr, informer)
}

func (w *resourceWatch) informer(key informerKey) (cache.SharedIndexInformer, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if informer, ok := w.informers[key]; ok {
		return informer, nil
	}
	informer := dynamicinformer.NewFilteredDynamicInformer(w.client, key.gvr, key.namespace, 0, cache.Indexers{}, func(opts *metav1.ListOptions) {
		opts.LabelSelector = w.labelKey()
	}).Informer()
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(o any) { w.observe(key, o, false) },
		UpdateFunc: func(_, o any) { w.observe(key, o, false) },
		DeleteFunc: func(o any) { w.observe(key, o, true) },
	})
	if err != nil {
		return nil, err
	}
	go informer.Run(w.stop)
	w.informers[key] = informer
	return informer, nil
}

// watch has the informers report on the resource, starting with what they already hold of it.
func (w *resourceWatch) watch(ctx context.Context, key resourceKey) error {
	informer, err := w.ensure(ctx, key.informerKey)
	if err != nil {
		return err
	}
	cached, found, err := informer.GetStore().GetByKey(cache.NewObjectName(key.namespace, key.name).String())
	if err != nil || !found {
		return err
	}
	w.observe(key.informerKey, cached, false)
	return nil
}

// theory-debt: the sync timeout is the only signal that the agent may not list or watch the resource type.
func (w *resourceWatch) waitSynced(ctx context.Context, gvr schema.GroupVersionResource, informer cache.SharedIndexInformer) error {
	syncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced) {
		return fmt.Errorf("timed out waiting to list and watch %s", gvr)
	}
	return nil
}

// observe sends the resource's state on outputs.
func (w *resourceWatch) observe(informer informerKey, o any, deleted bool) {
	if tombstone, ok := o.(cache.DeletedFinalStateUnknown); ok {
		o = tombstone.Obj
	}
	obj, ok := o.(*unstructured.Unstructured)
	if !ok {
		return
	}
	seen := observation{
		key:   resourceKey{informerKey: informer, name: obj.GetName()},
		state: resourceState{obj: obj, deleted: deleted},
	}
	select {
	case <-w.stop:
	case w.outputs <- seen:
	}
}

// evaluate returns the result of each node for which the observed resource has reached one, and stops expecting those nodes.
func (w *resourceWatch) evaluate(ctx context.Context, seen observation) map[string]wfv1.NodeResult {
	w.expectedMu.Lock()
	defer w.expectedMu.Unlock()
	results := map[string]wfv1.NodeResult{}
	for nodeID, expected := range w.expected[seen.key] {
		if result, done := resourceResult(ctx, expected, seen.state); done {
			results[nodeID] = result
			delete(w.expected[seen.key], nodeID)
		}
	}
	if len(w.expected[seen.key]) == 0 {
		delete(w.expected, seen.key)
	}
	return results
}

func resourceResult(ctx context.Context, expected expectedResource, state resourceState) (wfv1.NodeResult, bool) {
	jsonBytes, err := state.obj.MarshalJSON()
	if err != nil {
		return wfv1.NodeResult{Phase: wfv1.NodeError, Message: err.Error()}, true
	}
	waiting, condErr := matchConditions(ctx, jsonBytes, expected.successReqs, expected.failReqs)
	switch {
	case condErr == nil:
		outputs, err := resourceOutputs(ctx, expected.template, state.obj)
		if err != nil {
			return wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: err.Error()}, true
		}
		return wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: outputs}, true
	case !waiting:
		return wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: condErr.Error()}, true
	case state.deleted:
		return wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: "The resource has been deleted while its status was still being checked."}, true
	}
	return wfv1.NodeResult{}, false
}

// resourceOutputs resolves the template's output parameters against obj, or
// to their defaults when there is no object.
func resourceOutputs(ctx context.Context, tmpl *wfv1.Template, obj *unstructured.Unstructured) (*wfv1.Outputs, error) {
	outputs := tmpl.Outputs.DeepCopy()
	var jsonBytes []byte
	if obj != nil && slices.ContainsFunc(outputs.Parameters, needsJQRead) {
		withoutManagedFields := obj.DeepCopy()
		withoutManagedFields.SetManagedFields(nil)
		var err error
		if jsonBytes, err = withoutManagedFields.MarshalJSON(); err != nil {
			return nil, err
		}
	}
	for i, param := range outputs.Parameters {
		if param.ValueFrom == nil {
			continue
		}
		if obj == nil {
			value := ""
			if param.ValueFrom.Default != nil {
				value = param.ValueFrom.Default.String()
			}
			outputs.Parameters[i].Value = wfv1.AnyStringPtr(value)
			continue
		}
		value, ok, err := resourceParameterValue(ctx, param, obj, jsonBytes)
		if err != nil {
			return nil, err
		}
		if ok {
			outputs.Parameters[i].Value = wfv1.AnyStringPtr(value)
		}
	}
	return outputs, nil
}

// runResourceTask issues the task's request. For a delete, or a get that
// finds nothing, that is the task's whole result; otherwise it claims the
// resource for the informers to report on, and the task is Running.
func (we *WorkflowExecutor) runResourceTask(ctx context.Context) error {
	resource := we.Template.Resource
	if err := we.checkResourceDelete(); err != nil {
		return err
	}
	if err := os.MkdirAll(we.paths.Staging, 0o755); err != nil {
		return err
	}
	if err := we.StageFiles(ctx); err != nil {
		return err
	}
	obj, err := we.execResource(ctx, resource.Action, we.resourceManifestPath(), resource.Flags)
	if err != nil {
		return err
	}
	if obj == nil {
		outputs, err := resourceOutputs(ctx, &we.Template, nil)
		if err != nil {
			return err
		}
		return we.sink.Report(ctx, wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: outputs})
	}
	if err := we.sink.Report(ctx, wfv1.NodeResult{Phase: wfv1.NodeRunning}); err != nil {
		return err
	}
	key := resourceKey{informerKey: informerKey{gvr: inferGVR(*obj), namespace: obj.GetNamespace()}, name: obj.GetName()}
	if err := we.resourceWatch.expect(we.nodeID, key, &we.Template); err != nil {
		return err
	}
	if err := we.resourceWatch.claim(ctx, key); err != nil {
		return err
	}
	return we.resourceWatch.watch(ctx, key)
}

// ResourceAgentExecutor runs a workflow's resource tasks. Each task issues
// its request and claims its resource; the informers, which outlive the
// tasks, carry the results to the task set.
type ResourceAgentExecutor struct {
	WorkflowName      string
	workflowUID       string
	WorkflowInterface workflow.Interface
	process           *Process
	paths             TaskPaths
	watch             *resourceWatch
	taskWorkers       int
	requeueTime       time.Duration
}

// NewResourceAgentExecutor gives process the watch its resource tasks
// claim resources with.
func NewResourceAgentExecutor(process *Process, paths TaskPaths, wfClient workflow.Interface, dynamicClient dynamic.Interface, workflowName, workflowUID string, taskWorkers int, requeueTime time.Duration) *ResourceAgentExecutor {
	watch := newResourceWatch(dynamicClient, workflowUID)
	process.resourceWatch = watch
	return &ResourceAgentExecutor{
		WorkflowName:      workflowName,
		workflowUID:       workflowUID,
		WorkflowInterface: wfClient,
		process:           process,
		paths:             paths,
		watch:             watch,
		taskWorkers:       taskWorkers,
		requeueTime:       requeueTime,
	}
}

// Run runs the task set's resource tasks until the task set is deleted or
// the workflow completes.
func (re *ResourceAgentExecutor) Run(ctx context.Context) error {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithField("taskWorkers", re.taskWorkers).
		WithField("requeueTime", re.requeueTime).
		Info(ctx, "Starting resource agent")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	re.watch.stop = ctx.Done()

	source := &resourceTaskSource{tasks: make(chan Task), paths: re.paths}
	responses := make(chan response)
	taskSets := re.WorkflowInterface.ArgoprojV1alpha1().WorkflowTaskSets(re.process.Namespace)

	go patchTaskSetStatus(ctx, taskSets, re.WorkflowName, responses, re.requeueTime)
	go re.reportResults(ctx, responses)
	for range re.taskWorkers {
		h := &Harness{
			Process: re.process,
			Source:  source,
			Sink:    func(task Task) ResultSink { return resourceSink{nodeID: task.Config.NodeID, responses: responses} },
			Role:    ResourceRole,
		}
		go func() { _ = h.Run(ctx) }()
	}
	return watchTaskSet(ctx, taskSets, re.WorkflowName, func(taskSet *wfv1.WorkflowTaskSet) {
		source.feed(ctx, re.WorkflowName, types.UID(re.workflowUID), taskSet)
	})
}

// reportResults sends each resource's result to the patch worker once the
// informers have observed it.
func (re *ResourceAgentExecutor) reportResults(ctx context.Context, responses chan<- response) {
	for {
		select {
		case <-ctx.Done():
			return
		case seen := <-re.watch.outputs:
			for nodeID, result := range re.watch.evaluate(ctx, seen) {
				_ = resourceSink{nodeID: nodeID, responses: responses}.Report(ctx, result)
			}
		}
	}
}

// watchTaskSet calls onTaskSet with each version of the workflow's task
// set until the task set is deleted or the workflow completes.
func watchTaskSet(ctx context.Context, taskSets v1alpha1.WorkflowTaskSetInterface, name string, onTaskSet func(*wfv1.WorkflowTaskSet)) error {
	logger := logging.RequireLoggerFromContext(ctx)
	for {
		taskSetWatch, err := taskSets.Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
		if err != nil {
			return err
		}
		for event := range taskSetWatch.ResultChan() {
			logger.WithField("event_type", event.Type).Info(ctx, "TaskSet Event")
			if event.Type == watch.Deleted {
				return nil
			}
			taskSet, ok := event.Object.(*wfv1.WorkflowTaskSet)
			if !ok {
				return apierr.FromObject(event.Object)
			}
			if IsWorkflowCompleted(taskSet) {
				logger.Info(ctx, "Workflow completed... stopping")
				return nil
			}
			onTaskSet(taskSet)
		}
	}
}

var taskSetPatchBackoff = wait.Backoff{
	Duration: time.Second,
	Factor:   2,
	Jitter:   0.1,
	Steps:    5,
	Cap:      30 * time.Second,
}

// patchTaskSetStatus patches the results it receives into the task set's
// status, batched per requeueTime.
func patchTaskSetStatus(ctx context.Context, taskSets v1alpha1.WorkflowTaskSetInterface, name string, responses <-chan response, requeueTime time.Duration) {
	ticker := time.NewTicker(requeueTime)
	defer ticker.Stop()
	nodeResults := map[string]wfv1.NodeResult{}
	logger := logging.RequireLoggerFromContext(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case res := <-responses:
			nodeResults[res.NodeID] = *res.Result
		case <-ticker.C:
			if len(nodeResults) == 0 {
				continue
			}
			patch, err := json.Marshal(map[string]any{"status": wfv1.WorkflowTaskSetStatus{Nodes: nodeResults}})
			if err != nil {
				logger.WithError(err).Error(ctx, "Generating Patch Failed")
				continue
			}
			err = retry.OnError(taskSetPatchBackoff, func(retryErr error) bool {
				return argoerr.IsTransientErr(ctx, retryErr)
			}, func() error {
				_, patchErr := taskSets.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
				return patchErr
			})
			if err != nil {
				logger.WithError(err).Error(ctx, "TaskSet Patch Failed")
				if !argoerr.IsTransientErr(ctx, err) {
					for node := range nodeResults {
						nodeResults[node] = wfv1.NodeResult{
							Phase:   wfv1.NodeError,
							Message: fmt.Sprintf("task completed but an error occurred when patching its result: %s", err),
						}
					}
				}
				continue
			}
			nodeResults = map[string]wfv1.NodeResult{}
			logger.Info(ctx, "Patched TaskSet")
		}
	}
}
