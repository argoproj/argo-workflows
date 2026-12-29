package controller

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wffake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

// keepResourceVersions makes the fake API server give each write of a
// workflow a new resource version, and refuse one made from an older version
// with a conflict, as the real one does.
func (h *actorHarness) keepResourceVersions() {
	h.t.Helper()
	c := h.controller.wfclientset.(*wffake.Clientset)
	gvr := wfv1.SchemeGroupVersion.WithResource("workflows")
	var mu sync.Mutex
	version := 1
	c.PrependReactor("update", "workflows", func(action k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		wf := action.(k8stesting.UpdateAction).GetObject().(*wfv1.Workflow)
		stored, err := c.Tracker().Get(gvr, wf.Namespace, wf.Name)
		if err != nil {
			return true, nil, err
		}
		if stored.(*wfv1.Workflow).ResourceVersion != wf.ResourceVersion {
			return true, nil, apierr.NewConflict(gvr.GroupResource(), wf.Name, errors.New("the object has been modified"))
		}
		version++
		wf.ResourceVersion = strconv.Itoa(version)
		return false, nil, nil
	})
	h.updateStored(func(*wfv1.Workflow) {})
}

// A controller that has just started to lead can operate on a copy of the
// workflow from before its step's actor was recorded. It makes a record of its
// own, and must not write it over the running actor's, which would then never
// be deleted: the operation writes nothing, and the workflow is operated on
// again from a newer copy.
func TestActorOutdatedCopyKeepsRecord(t *testing.T) {
	queue := &delayQueue{}
	h := newActorHarness(t, ownStep, pollHourly, queue)
	h.keepResourceVersions()
	outdated := h.stored()
	require.Empty(t, outdated.Status.Actors)
	node := h.dispatch("a0")
	require.NotNil(t, node.ActorTask)
	before := h.stored()
	queue.take()

	// A new leader has written no version of the workflow.
	delete(h.controller.lastWrittenVersions.versions, outdated.UID)
	woc := newWorkflowOperationCtx(h.ctx(), outdated.DeepCopy(), h.controller)
	woc.operate(h.ctx())
	require.Len(t, woc.wf.Status.Actors, 1)
	require.NotEqual(t, node.ActorTask.ActorName, woc.wf.Status.Actors[0].Name, "the operation made another record")

	assert.Equal(t, before, h.stored(), "nothing of the operation is written")
	assert.Contains(t, queue.take(), time.Second, "the workflow is queued again")
	skipped, _ := h.controller.isOutdated(h.ctx(), outdated)
	assert.True(t, skipped, "and not operated on from the outdated copy again")

	h.handOut(node.ID)
	h.complete(node.ID, wfv1.NodeSucceeded, "")
	h.reconcile()
	h.reconcile()
	assert.Equal(t, wfv1.NodeSucceeded, h.node("a0").Phase)
	assert.Equal(t, 1, countStarts(h.rt), "the step has one actor")
	assert.Empty(t, h.rt.Actors("default"), "which is deleted")
}

// processCopy has the informer hold wf, queues it, and processes the queue's
// next item.
func (h *actorHarness) processCopy(wf *wfv1.Workflow) {
	h.t.Helper()
	un, err := wfutil.ToUnstructured(wf)
	require.NoError(h.t, err)
	require.NoError(h.t, h.controller.wfInformer.GetIndexer().Update(un))
	h.controller.wfQueue.Add(wf.Namespace + "/" + wf.Name)
	require.True(h.t, h.controller.processNextItem(h.ctx()))
}

// startLeading makes the controller know no version of the workflow, as one
// that has just started to lead.
func (h *actorHarness) startLeading() {
	h.controller.lastWrittenVersions.mutex.Lock()
	defer h.controller.lastWrittenVersions.mutex.Unlock()
	delete(h.controller.lastWrittenVersions.versions, h.wf.UID)
}

// The controller does not operate on an outdated copy of a workflow with
// actors, even if it has just started to lead, or cannot compare resource
// versions: the copy's record of an actor that has since been deleted would
// have the actor created again, with no record left to delete it by.
func TestActorOutdatedCopyStartsNoActor(t *testing.T) {
	for name, outdatedVersion := range map[string]string{"new leader": "", "versions not comparable": "not-a-number"} {
		t.Run(name, func(t *testing.T) {
			queue := &delayQueue{}
			h := newActorHarness(t, ownStep, pollHourly, queue)
			h.keepResourceVersions()
			h.readyForStarts()
			outdated := h.stored()
			require.Len(t, outdated.Status.Actors, 1)
			h.runStep("a0")
			h.reconcile()
			require.Empty(t, h.stored().Status.Actors)
			require.Equal(t, 1, countStarts(h.rt))
			before := h.stored()

			if outdatedVersion == "" {
				h.startLeading()
			} else {
				outdated.ResourceVersion = outdatedVersion
			}
			queue.take()
			h.processCopy(outdated)
			assert.Contains(t, queue.take(), time.Second, "tried again soon")
			h.runCalls()
			assert.Equal(t, 1, countStarts(h.rt), "the actor is not created again")
			assert.Empty(t, h.rt.Actors("default"))
			assert.Equal(t, before, h.stored())
		})
	}
}

// The latest version of a workflow with actors is read once, by the first
// reconcile of a new leader, which operates on the workflow if its copy is the
// latest, and does nothing if it cannot tell. That of another workflow is not
// read.
func TestActorVersionRead(t *testing.T) {
	reads := func(h *actorHarness, fail error) *atomic.Int32 {
		n := &atomic.Int32{}
		h.controller.wfclientset.(*wffake.Clientset).PrependReactor("get", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
			n.Add(1)
			return fail != nil, nil, fail
		})
		return n
	}
	t.Run("latest copy", func(t *testing.T) {
		h := newActorHarness(t, ownStep, pollHourly)
		h.keepResourceVersions()
		h.readyForStarts()
		h.startLeading()
		wf := h.stored()
		n := reads(h, nil)
		h.processCopy(wf)
		assert.Equal(t, int32(1), n.Load())
		h.runCalls()
		assert.Equal(t, 1, countStarts(h.rt), "the workflow is operated on")
		wf = h.stored()
		n.Store(0)
		h.processCopy(wf)
		assert.Zero(t, n.Load(), "read once")
	})
	t.Run("outdated copy", func(t *testing.T) {
		h := newActorHarness(t, ownStep, pollHourly)
		h.keepResourceVersions()
		h.readyForStarts()
		outdated := h.stored()
		h.updateStored(func(*wfv1.Workflow) {})
		h.startLeading()
		n := reads(h, nil)
		h.processCopy(outdated)
		h.processCopy(outdated)
		assert.Equal(t, int32(1), n.Load(), "read once, though the workflow was not operated on")
	})
	t.Run("read fails", func(t *testing.T) {
		h := newActorHarness(t, ownStep, pollHourly)
		h.keepResourceVersions()
		h.readyForStarts()
		h.startLeading()
		wf := h.stored()
		calls, _ := h.controller.actorRuntime.forOperation(h.ctx(), "default/actors")
		n := reads(h, errors.New("connection refused"))
		h.processCopy(wf)
		assert.Equal(t, int32(1), n.Load())
		rec := wf.Status.Actors[0]
		asked, _ := calls.Asked(actors.ActorRef{Namespace: "default", Name: rec.Name}, rec.LastNodeID, actorCallOps...)
		assert.False(t, asked, "the workflow is not operated on")
	})
	t.Run("recreated", func(t *testing.T) {
		h := newActorHarness(t, ownStep, pollHourly)
		h.keepResourceVersions()
		h.readyForStarts()
		h.startLeading()
		wf := h.stored()
		h.updateStored(func(wf *wfv1.Workflow) { wf.UID = "another" })
		_, err := h.controller.actorsCopyOutdated(h.ctx(), wf)
		assert.ErrorContains(t, err, "recreated")
	})
	t.Run("no actors", func(t *testing.T) {
		h := newActorHarness(t, ownStep)
		wf := h.stored()
		n := reads(h, nil)
		outdated, err := h.controller.actorsCopyOutdated(h.ctx(), wf)
		require.NoError(t, err)
		assert.False(t, outdated)
		assert.Zero(t, n.Load())
	})
}

// An operation's changes are merged onto a newer version of the workflow,
// unless that would drop an actor's record or the actors finalizer.
func TestActorMergeOntoNewerVersion(t *testing.T) {
	const other = "example.com/other"
	addActor := func(name string) func(*wfv1.Workflow) {
		return func(wf *wfv1.Workflow) {
			wf.Status.Actors = append(wf.Status.Actors, wfv1.ActorStatus{Name: name, State: wfv1.ActorRunning})
		}
	}
	addFinalizer := func(name string) func(*wfv1.Workflow) {
		return func(wf *wfv1.Workflow) { wf.Finalizers = append(wf.Finalizers, name) }
	}
	label := func(wf *wfv1.Workflow) { wf.Labels = map[string]string{"by": "someone"} }
	message := func(wf *wfv1.Workflow) { wf.Status.Message = "changed" }
	for name, tc := range map[string]struct {
		// operation changes the copy operated on, and latest the stored
		// workflow meanwhile.
		operation, latest func(*wfv1.Workflow)
		refused           bool
	}{
		"both changed the actors":                       {addActor("mine"), addActor("theirs"), true},
		"only the operation changed the actors":         {addActor("mine"), label, false},
		"only the newer version changed the actors":     {message, addActor("theirs"), false},
		"neither changed the actors":                    {message, label, false},
		"finalizers changed, actors finalizer is new":   {addFinalizer(other), addFinalizer(common.FinalizerActors), true},
		"finalizers changed, no new actors finalizer":   {addFinalizer(other), label, false},
		"finalizers unchanged, actors finalizer is new": {message, addFinalizer(common.FinalizerActors), false},
	} {
		t.Run(name, func(t *testing.T) {
			queue := &delayQueue{}
			h := newActorHarness(t, ownStep, queue)
			h.keepResourceVersions()
			woc := newWorkflowOperationCtx(h.ctx(), h.stored(), h.controller)
			h.updateStored(tc.latest)
			latest := h.stored()
			queue.take()

			tc.operation(woc.wf)
			woc.updated = true
			woc.persistUpdates(h.ctx())
			if tc.refused {
				assert.Equal(t, latest, h.stored(), "nothing is written")
				assert.True(t, woc.reapplyFailed)
				assert.Equal(t, []time.Duration{time.Second}, queue.take())
				return
			}
			want := latest.DeepCopy()
			tc.operation(want)
			got := h.stored()
			assert.NotEqual(t, latest.ResourceVersion, got.ResourceVersion)
			assert.Equal(t, want.Labels, got.Labels)
			assert.Equal(t, want.Finalizers, got.Finalizers)
			assert.Equal(t, want.Status.Message, got.Status.Message)
			assert.Equal(t, want.Status.Actors, got.Status.Actors)
			assert.False(t, woc.reapplyFailed)
			assert.Empty(t, queue.take())
		})
	}
}
