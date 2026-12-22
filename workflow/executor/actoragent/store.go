package actoragent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	wfinformers "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/dispatch"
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
	// changes wakes the long polls on every event.
	changes dispatch.Changes
}

// newStore returns the store of the workflow's task set and results.
func newStore(client versioned.Interface, namespace, workflowName string) *store {
	s := &store{client: client, namespace: namespace, workflowName: workflowName}
	// The workflow's task set has the workflow's name; its results carry its
	// label.
	s.taskSets = s.withHandlers(wfinformers.NewFilteredWorkflowTaskSetInformer(client, namespace, 0, cache.Indexers{}, func(o *metav1.ListOptions) {
		o.FieldSelector = fields.OneTermEqualSelector("metadata.name", workflowName).String()
	}))
	s.results = s.withHandlers(wfinformers.NewFilteredWorkflowTaskResultInformer(client, namespace, 0, cache.Indexers{}, func(o *metav1.ListOptions) {
		o.LabelSelector = labels.SelectorFromSet(labels.Set{common.LabelKeyWorkflow: workflowName}).String()
	}))
	return s
}

// withHandlers strips the managed fields of what informer caches, and
// wakes the long polls on its every event.
func (s *store) withHandlers(informer cache.SharedIndexInformer) cache.SharedIndexInformer {
	//nolint:errcheck // the error only happens if the informer was already started, and it hasn't been
	informer.SetTransform(informerutil.StripManagedFields)
	//nolint:errcheck // the error only happens if the informer was stopped, and it hasn't even started
	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { s.changes.Wake() },
		UpdateFunc: func(any, any) { s.changes.Wake() },
		DeleteFunc: func(any) { s.changes.Wake() },
	})
	return informer
}

// syncTimeout is the longest the store's caches may take to fill. The
// informers retry a failed list or watch until ctx ends, so caches that
// never fill, as when argo-agent may not list the task sets or results,
// would otherwise go unnoticed.
var syncTimeout = 2 * time.Minute

// run starts the informers, which stop when ctx ends, and waits for their
// caches to fill, for at most syncTimeout.
func (s *store) run(ctx context.Context) error {
	go s.taskSets.RunWithContext(ctx)
	go s.results.RunWithContext(ctx)
	waitCtx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	if !cache.WaitForCacheSync(waitCtx.Done(), s.taskSets.HasSynced, s.results.HasSynced) {
		return fmt.Errorf("failed to read the workflow's task set and task results: %w", waitCtx.Err())
	}
	return nil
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

// maxHandedOutBytes bounds the record: the API server takes at most 256 KiB
// of annotations on an object.
const maxHandedOutBytes = 128 << 10

// handedOut is what argo-agent needs to take a task's final result once the
// controller has taken the task out of the task set, kept in the result's
// common.AnnotationKeyActorTask annotation: the actor it was handed to, and
// what its result's outputs are checked against (restore).
type handedOut struct {
	// ActorTask has only its actor's name.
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
		ActorTask: wfv1.ActorTask{ActorName: at.ActorName},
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
	metav1.SetMetaDataAnnotation(&result.ObjectMeta, common.AnnotationKeyActorTask, string(data))
	return nil
}

// handedOutTo is the record on result of who its task was handed to, if it
// has one.
func handedOutTo(result *wfv1.WorkflowTaskResult) (handedOut, bool) {
	var record handedOut
	err := json.Unmarshal([]byte(result.Annotations[common.AnnotationKeyActorTask]), &record)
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
	record := result.Annotations[common.AnnotationKeyActorTask]
	if err != nil || completed(live) || live.Annotations[common.AnnotationKeyActorTask] == record {
		return live, err
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		// A result replaced since it was read is refused.
		"uid":         live.UID,
		"annotations": map[string]string{common.AnnotationKeyActorTask: record},
	}})
	if err != nil {
		return nil, err
	}
	return results.Patch(ctx, result.Name, types.MergePatchType, patch, metav1.PatchOptions{})
}

// getTaskSet reads the workflow's task set from the API server.
func (s *store) getTaskSet(ctx context.Context) (*wfv1.WorkflowTaskSet, error) {
	return s.client.ArgoprojV1alpha1().WorkflowTaskSets(s.namespace).Get(ctx, s.workflowName, metav1.GetOptions{})
}

// getResult reads the node's task result from the API server.
func (s *store) getResult(ctx context.Context, nodeID string) (*wfv1.WorkflowTaskResult, error) {
	return s.client.ArgoprojV1alpha1().WorkflowTaskResults(s.namespace).Get(ctx, nodeID, metav1.GetOptions{})
}

// patchResult writes to the task result with the uid, only while it is
// incomplete: the patch tests both first, so a result completed, replaced
// or deleted since it was read is left alone and errStale returned. It
// completes the result with r if complete is set, and otherwise writes only
// r's progress, if set.
func (s *store) patchResult(ctx context.Context, nodeID string, uid types.UID, r wfv1.NodeResult, complete bool) error {
	patch := dispatch.ResultPatch{UID: uid, Incomplete: true}
	if complete {
		patch = patch.Completing(r)
	} else if r.Progress != "" {
		patch.Progress = &r.Progress
	}
	err := dispatch.PatchResult(ctx, s.client, s.namespace, nodeID, patch)
	if errors.Is(err, dispatch.ErrStale) || errors.Is(err, dispatch.ErrNotFound) {
		return fmt.Errorf("%w: %w", errStale, err)
	}
	return err
}
