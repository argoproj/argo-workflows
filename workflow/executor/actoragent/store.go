package actoragent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// errStale is a write refused because the task's result is no longer the
// one it was meant for: completed, or replaced.
var errStale = errors.New("the task's result was completed or replaced")

// store is argo-agent's view of the workflow's WorkflowTaskSet and
// WorkflowTaskResults, through informers, and its writes to the results.
// It holds nothing the API server doesn't: a restarted argo-agent rebuilds
// the same view by listing them again.
type store struct {
	client       versioned.Interface
	namespace    string
	workflowName string
	taskSets     cache.SharedIndexInformer
	results      cache.SharedIndexInformer

	mu sync.Mutex
	// changed is closed and replaced on every event.
	changed chan struct{}
}

// newStore returns the store of the workflow's task set and results.
// onWatch, if set, is called once each informer's watch has started.
func newStore(client versioned.Interface, namespace, workflowName string, onWatch func()) *store {
	s := &store{client: client, namespace: namespace, workflowName: workflowName, changed: make(chan struct{})}
	taskSets := client.ArgoprojV1alpha1().WorkflowTaskSets(namespace)
	results := client.ArgoprojV1alpha1().WorkflowTaskResults(namespace)
	// The workflow's task set has the workflow's name; its results carry its
	// label.
	byName := func(o *metav1.ListOptions) {
		o.FieldSelector = fields.OneTermEqualSelector("metadata.name", workflowName).String()
	}
	byLabel := func(o *metav1.ListOptions) {
		o.LabelSelector = labels.SelectorFromSet(labels.Set{common.LabelKeyWorkflow: workflowName}).String()
	}
	s.taskSets = s.informer(&wfv1.WorkflowTaskSet{}, byName, onWatch,
		func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) { return taskSets.List(ctx, o) },
		func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			return taskSets.Watch(ctx, o)
		})
	s.results = s.informer(&wfv1.WorkflowTaskResult{}, byLabel, onWatch,
		func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) { return results.List(ctx, o) },
		func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) { return results.Watch(ctx, o) })
	return s
}

func (s *store) informer(
	obj runtime.Object,
	tweak func(*metav1.ListOptions),
	onWatch func(),
	list func(context.Context, metav1.ListOptions) (runtime.Object, error),
	start func(context.Context, metav1.ListOptions) (watch.Interface, error),
) cache.SharedIndexInformer {
	var once sync.Once
	informer := cache.NewSharedIndexInformer(cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			tweak(&o)
			return list(ctx, o)
		},
		WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			tweak(&o)
			w, err := start(ctx, o)
			if onWatch != nil {
				once.Do(onWatch)
			}
			return w, err
		},
	}, s.client), obj, 0, cache.Indexers{})
	//nolint:errcheck // the error only happens if the informer was already started, and it hasn't been
	informer.SetTransform(informerutil.StripManagedFields)
	//nolint:errcheck // the error only happens if the informer was stopped, and it hasn't even started
	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { s.wake() },
		UpdateFunc: func(any, any) { s.wake() },
		DeleteFunc: func(any) { s.wake() },
	})
	return informer
}

// run starts the informers, which stop when ctx ends, and waits for their
// caches to fill.
func (s *store) run(ctx context.Context) error {
	go s.taskSets.RunWithContext(ctx)
	go s.results.RunWithContext(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), s.taskSets.HasSynced, s.results.HasSynced) {
		return fmt.Errorf("failed to read the workflow's task set and task results: %w", ctx.Err())
	}
	return nil
}

func (s *store) wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.changed)
	s.changed = make(chan struct{})
}

// next returns a channel closed on the next change to the task set or a
// result. Take it before reading the caches, so a change while reading
// isn't missed.
func (s *store) next() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// taskSet is the workflow's cached task set, or nil.
func (s *store) taskSet() *wfv1.WorkflowTaskSet {
	obj, ok, _ := s.taskSets.GetStore().GetByKey(s.namespace + "/" + s.workflowName)
	if !ok {
		return nil
	}
	ts, _ := obj.(*wfv1.WorkflowTaskSet)
	if ts == nil || ts.DeletionTimestamp != nil {
		return nil
	}
	return ts
}

// dispatched is the actor task of the node, with its template, if the
// task set offers it.
func (s *store) dispatched(nodeID string) (wfv1.ActorTask, wfv1.Template, bool) {
	ts := s.taskSet()
	if ts == nil {
		return wfv1.ActorTask{}, wfv1.Template{}, false
	}
	at, ok := ts.Spec.ActorDispatch[nodeID]
	if !ok {
		return wfv1.ActorTask{}, wfv1.Template{}, false
	}
	tmpl, ok := ts.Spec.Tasks[nodeID]
	return at, tmpl, ok
}

// cachedResult is the node's cached task result, or nil.
func (s *store) cachedResult(nodeID string) *wfv1.WorkflowTaskResult {
	obj, ok, _ := s.results.GetStore().GetByKey(s.namespace + "/" + nodeID)
	if !ok {
		return nil
	}
	result, _ := obj.(*wfv1.WorkflowTaskResult)
	return result
}

// completed reports whether a task result is complete: its node's outcome
// is decided.
func completed(result *wfv1.WorkflowTaskResult) bool {
	return result != nil && result.Labels[common.LabelKeyReportOutputsCompleted] == "true"
}

// annotationHandedOut is, on a task's result, the handedOut record of who
// argo-agent handed the task to. Only argo-agent reads and writes it.
const annotationHandedOut = workflow.WorkflowFullName + "/actor-task"

// maxHandedOutBytes bounds the record: the API server takes at most 256 KiB
// of annotations on an object.
const maxHandedOutBytes = 128 << 10

// handedOut is what argo-agent needs to take a task's final result once the
// controller has taken the task out of the task set: the actor it was handed
// to, and what its result's outputs are checked against (restore).
type handedOut struct {
	// ActorTask has only its actor's name and scope.
	ActorTask wfv1.ActorTask `json:"actorTask"`
	// Template has only its outputs and archive location.
	Template wfv1.Template `json:"template"`
}

// recordHandedOut records on result that its task, with the template the
// controller wrote, is handed to at's actor. Outputs too large to record are
// left out: if the task is interrupted, its final result is then stored
// without them.
func recordHandedOut(result *wfv1.WorkflowTaskResult, at wfv1.ActorTask, tmpl wfv1.Template) error {
	record := handedOut{
		ActorTask: wfv1.ActorTask{ActorName: at.ActorName, Scope: at.Scope},
		Template:  wfv1.Template{Outputs: tmpl.Outputs, ArchiveLocation: tmpl.ArchiveLocation},
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(data) > maxHandedOutBytes {
		record.Template = wfv1.Template{}
		if data, err = json.Marshal(record); err != nil {
			return err
		}
	}
	metav1.SetMetaDataAnnotation(&result.ObjectMeta, annotationHandedOut, string(data))
	return nil
}

// handedOutTo is the record on result of who its task was handed to, if it
// has one.
func handedOutTo(result *wfv1.WorkflowTaskResult) (handedOut, bool) {
	var record handedOut
	err := json.Unmarshal([]byte(result.Annotations[annotationHandedOut]), &record)
	return record, err == nil
}

// createResult creates the node's task result, or returns the one that
// already exists, as after argo-agent restarted, with result's record of
// who the task is handed to: the controller may have given it to another
// actor since.
func (s *store) createResult(ctx context.Context, result *wfv1.WorkflowTaskResult) (*wfv1.WorkflowTaskResult, error) {
	results := s.client.ArgoprojV1alpha1().WorkflowTaskResults(s.namespace)
	created, err := results.Create(ctx, result, metav1.CreateOptions{})
	if !apierr.IsAlreadyExists(err) {
		return created, err
	}
	live, err := results.Get(ctx, result.Name, metav1.GetOptions{})
	record := result.Annotations[annotationHandedOut]
	if err != nil || completed(live) || live.Annotations[annotationHandedOut] == record {
		return live, err
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		// A result replaced since it was read is refused.
		"uid":         live.UID,
		"annotations": map[string]string{annotationHandedOut: record},
	}})
	if err != nil {
		return nil, err
	}
	return results.Patch(ctx, result.Name, types.MergePatchType, patch, metav1.PatchOptions{})
}

// getResult reads the node's task result from the API server.
func (s *store) getResult(ctx context.Context, nodeID string) (*wfv1.WorkflowTaskResult, error) {
	return s.client.ArgoprojV1alpha1().WorkflowTaskResults(s.namespace).Get(ctx, nodeID, metav1.GetOptions{})
}

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

var jsonPointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

func labelPath(key string) string {
	return "/metadata/labels/" + jsonPointerEscaper.Replace(key)
}

// patchResult writes to the task result with the uid, only while it is
// incomplete: the patch tests both first, so a result completed or
// replaced since it was read is left alone and errStale returned. It
// completes the result if complete is set, and writes the fields of r that
// are set: phase, message, outputs and progress.
func (s *store) patchResult(ctx context.Context, nodeID string, uid types.UID, r wfv1.NodeResult, complete bool) error {
	ops := []jsonPatchOp{{Op: "test", Path: labelPath(common.LabelKeyReportOutputsCompleted), Value: "false"}}
	if uid != "" {
		ops = append(ops, jsonPatchOp{Op: "test", Path: "/metadata/uid", Value: string(uid)})
	}
	if complete {
		ops = append(ops,
			jsonPatchOp{Op: "add", Path: labelPath(common.LabelKeyReportOutputsCompleted), Value: "true"},
			jsonPatchOp{Op: "add", Path: "/phase", Value: r.Phase},
			jsonPatchOp{Op: "add", Path: "/message", Value: r.Message},
		)
	}
	if r.Outputs != nil {
		ops = append(ops, jsonPatchOp{Op: "add", Path: "/outputs", Value: r.Outputs})
	}
	if r.Progress != "" {
		ops = append(ops, jsonPatchOp{Op: "add", Path: "/progress", Value: r.Progress})
	}
	data, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	_, err = s.client.ArgoprojV1alpha1().WorkflowTaskResults(s.namespace).Patch(ctx, nodeID, types.JSONPatchType, data, metav1.PatchOptions{})
	switch {
	case apierr.IsNotFound(err):
		return fmt.Errorf("%w: %w", errStale, err)
	case apierr.IsInvalid(err):
		// A failed test is reported as Invalid, as is an invalid patched
		// object: only the live result tells them apart.
		live, getErr := s.getResult(ctx, nodeID)
		if getErr == nil && (completed(live) || (uid != "" && live.UID != uid)) {
			return fmt.Errorf("%w: %w", errStale, err)
		}
	}
	return err
}
