//go:build !windows

package actoragent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/actor"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/emissary"
)

// This file tests argo-agent together with the executor in an actor.

// startGateway stands in for Substrate's egress gateway between the actor
// actorName and h's argo-agent: it replaces the executor's placeholder with
// the actor's token. It returns the gateway's URL.
func (h *harness) startGateway(actorName string) string {
	h.t.Helper()
	agent, err := url.Parse(h.url)
	require.NoError(h.t, err)
	token := h.token(actorName)
	gateway := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(agent)
		r.Out.Header.Set("Authorization", "Bearer "+token)
	}})
	h.t.Cleanup(gateway.Close)
	return gateway.URL
}

// startExecutor runs the executor of the actor actorName against h's
// argo-agent until the test ends.
func (h *harness) startExecutor(actorName string) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(h.ctx)
	process, err := executor.NewProcess(ctx, nil, nil, nil,
		func(paths executor.TaskPaths) executor.ContainerRuntimeExecutor {
			return emissary.New(paths.VarRunArgo)
		},
		executor.ProcessConfig{
			TerminationGracePeriod: time.Second,
			TaskResultRetryTimeout: 500 * time.Millisecond,
			Actor:                  executor.ActorProcessConfig{Environ: []string{"PATH=" + os.Getenv("PATH")}}, //nolint:forbidigo // the test commands need the PATH of the test process
		})
	require.NoError(h.t, err)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(h.t, err)
	nameFile := filepath.Join(h.t.TempDir(), "name")
	require.NoError(h.t, os.WriteFile(nameFile, []byte("key-"+actorName), 0o600))
	tasksDir := h.t.TempDir()
	gatewayURL := h.startGateway(actorName)
	done := make(chan error, 1)
	go func() {
		done <- actor.Run(ctx, process, actor.Config{
			Client:   &actor.Client{AgentURL: gatewayURL, NameFile: nameFile},
			Listener: listener,
			TasksDir: tasksDir,
		})
	}()
	h.t.Cleanup(func() {
		cancel()
		assert.ErrorIs(h.t, <-done, context.Canceled)
	})
}

// finalResult waits for the node's result to be complete.
func (h *harness) finalResult(nodeID string) *wfv1.WorkflowTaskResult {
	h.t.Helper()
	var final *wfv1.WorkflowTaskResult
	require.Eventually(h.t, func() bool {
		r, err := h.client.ArgoprojV1alpha1().WorkflowTaskResults(testNamespace).Get(h.ctx, nodeID, metav1.GetOptions{})
		final = r
		return err == nil && completed(r)
	}, 10*time.Second, 20*time.Millisecond, "the step never ended")
	return final
}

// shellTaskSet is a task set that dispatches one task, running script with
// sh, to the actor a-1.
func shellTaskSet(nodeID, script string) *wfv1.WorkflowTaskSet {
	ts := taskSet(map[string]string{nodeID: "a-1"})
	tmpl := ts.Spec.Tasks[nodeID]
	tmpl.Container.Command = []string{"/bin/sh", "-c", script}
	ts.Spec.Tasks[nodeID] = tmpl
	return ts
}

// TestResultTooLargeEndsTask checks that a result that can never be stored
// ends its step with a short error instead of being sent again forever,
// whoever refuses it, and that a step's own failure is kept.
func TestResultTooLargeEndsTask(t *testing.T) {
	const size = 100 << 10
	// What the API server answers a patch with above each limit: its own on
	// a request, etcd's on one, and its etcd client's on a message.
	refusals := map[string]error{
		"API server": apierr.NewRequestEntityTooLargeError("limit is 3145728"),
		"etcd": &apierr.StatusError{ErrStatus: metav1.Status{
			Status: metav1.StatusFailure, Code: http.StatusInternalServerError, Message: "etcdserver: request is too large",
		}},
		"etcd client": &apierr.StatusError{ErrStatus: metav1.Status{
			Status: metav1.StatusFailure, Code: http.StatusInternalServerError, Message: "rpc error: code = ResourceExhausted desc = trying to send message larger than max (2163613 vs. 2097152)",
		}},
		"validation": apierr.NewInvalid(wfv1.SchemeGroupVersion.WithKind("WorkflowTaskResult").GroupKind(), "wf-1", nil),
		"argo-agent": nil,
	}
	for name, refusal := range refusals {
		for exit, want := range map[int]struct {
			phase   wfv1.NodePhase
			message string
		}{
			0: {wfv1.NodeError, "the step's result can't be stored"},
			3: {wfv1.NodeFailed, "main: Error (exit code 3); the step's result can't be stored"},
		} {
			t.Run(fmt.Sprintf("%s, exit code %d", name, exit), func(t *testing.T) {
				n := size
				if refusal == nil {
					n = 5 << 20
				}
				out := filepath.Join(t.TempDir(), "out")
				ts := shellTaskSet("wf-1", fmt.Sprintf("head -c %d /dev/zero | tr '\\0' x > %s; exit %d", n, out, exit))
				tmpl := ts.Spec.Tasks["wf-1"]
				tmpl.Outputs.Parameters = []wfv1.Parameter{{Name: "big", ValueFrom: &wfv1.ValueFrom{Path: out}}}
				ts.Spec.Tasks["wf-1"] = tmpl
				h := newHarness(t, ts)
				h.client.PrependReactor("patch", "workflowtaskresults", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return refusal != nil && len(action.(k8stesting.PatchAction).GetPatch()) > size, nil, refusal
				})
				h.startExecutor("a-1")

				r := h.finalResult("wf-1")
				assert.Equal(t, want.phase, r.Phase)
				assert.True(t, strings.HasPrefix(r.Message, want.message), r.Message)
				assert.Less(t, len(r.Message), 1000)
				assert.NotContains(t, r.Message, "xxxx")
				require.NotNil(t, r.Outputs)
				assert.Empty(t, r.Outputs.Parameters)
				assert.Equal(t, fmt.Sprint(exit), *r.Outputs.ExitCode)
			})
		}
	}
}

// TestResultRetriedUntilStored checks that a result the API server refuses
// for now, for longer than the executor's retry timeout, is written once
// it takes it, as it was.
func TestResultRetriedUntilStored(t *testing.T) {
	for name, refusal := range map[string]error{
		"unavailable":    apierr.NewServiceUnavailable("restarting"),
		"internal error": apierr.NewInternalError(errors.New("etcdserver: no leader")),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, shellTaskSet("wf-1", "true"))
			var refusing atomic.Bool
			refusing.Store(true)
			var attempts atomic.Int32
			h.client.PrependReactor("patch", "workflowtaskresults", func(k8stesting.Action) (bool, runtime.Object, error) {
				attempts.Add(1)
				return refusing.Load(), nil, refusal
			})
			h.startExecutor("a-1")
			// Once within the retry timeout, once as it gives up, and once
			// more on its own.
			require.Eventually(t, func() bool { return attempts.Load() >= 3 }, 15*time.Second, 20*time.Millisecond)
			assert.False(t, completed(h.result("wf-1")))
			refusing.Store(false)
			r := h.finalResult("wf-1")
			assert.Equal(t, wfv1.NodeSucceeded, r.Phase, r.Message)
		})
	}
}

// objectStore is an S3 store that takes any PUT, by path.
type objectStore struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string]string
}

func newObjectStore(t *testing.T) *objectStore {
	st := &objectStore{objects: map[string]string{}}
	st.Server = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		st.mu.Lock()
		defer st.mu.Unlock()
		st.objects[r.URL.Path] = string(data)
	}))
	t.Cleanup(st.Close)
	return st
}

func (st *objectStore) object(key string) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.objects[key]
}

// TestInterruptedTaskReportsOutputs interrupts a running step, which
// removes it from the task set, and checks that its final report, with what
// it wrote until it stopped, is stored: its outputs and its log at their
// real locations.
func TestInterruptedTaskReportsOutputs(t *testing.T) {
	st := newObjectStore(t)
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	ts := shellTaskSet("wf-1", fmt.Sprintf(`cd %s; trap 'echo stopping; echo late > out; echo late > art; exit 0' TERM; touch started; while true; do sleep 0.1; done`, dir))
	tmpl := ts.Spec.Tasks["wf-1"]
	tmpl.Outputs.Parameters = []wfv1.Parameter{{Name: "p", GlobalName: "g", ValueFrom: &wfv1.ValueFrom{Path: filepath.Join(dir, "out")}}}
	tmpl.Outputs.Artifacts = []wfv1.Artifact{{Name: "art", Path: filepath.Join(dir, "art")}}
	tmpl.ArchiveLocation = &wfv1.ArtifactLocation{
		ArchiveLogs: new(true),
		S3:          &wfv1.S3Artifact{S3Bucket: s3Bucket(strings.TrimPrefix(st.URL, "http://"), "us-east-1", true), Key: "my-wf/wf-1"},
	}
	ts.Spec.Tasks["wf-1"] = tmpl
	h := newHarness(t, ts)
	require.NoError(t, h.server.signer.kube.(*kubefake.Clientset).Tracker().Add(s3Keys()))
	h.startExecutor("a-1")
	require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 10*time.Second, 20*time.Millisecond)

	h.interrupt()

	r := h.finalResult("wf-1")
	assert.Equal(t, wfv1.NodeFailed, r.Phase)
	assert.Equal(t, "the task was interrupted", r.Message)
	require.NotNil(t, r.Outputs)
	require.Len(t, r.Outputs.Parameters, 1)
	assert.Equal(t, "late", r.Outputs.Parameters[0].Value.String())
	assert.Equal(t, "g", r.Outputs.Parameters[0].GlobalName)
	require.Len(t, r.Outputs.Artifacts, 2)
	assert.Equal(t, "my-wf/wf-1/art.tgz", r.Outputs.Artifacts[0].S3.Key)
	assert.Equal(t, "my-wf/wf-1/main.log", r.Outputs.Artifacts[1].S3.Key)
	assert.NotEmpty(t, st.object("/my-bucket/my-wf/wf-1/art.tgz"))
	assert.Contains(t, st.object("/my-bucket/my-wf/wf-1/main.log"), "stopping\n", "what it wrote after the interrupt too")
}

// interrupt takes the task wf-1 out of the task set, as the controller
// does, and waits for argo-agent to see it.
func (h *harness) interrupt() {
	h.t.Helper()
	h.updateTaskSet(func(ts *wfv1.WorkflowTaskSet) {
		delete(ts.Spec.ActorDispatch, "wf-1")
		delete(ts.Spec.Tasks, "wf-1")
	})
	require.Eventually(h.t, func() bool {
		_, _, ok := h.server.store.dispatched("wf-1")
		return !ok
	}, 5*time.Second, 10*time.Millisecond)
}

// TestInterruptedTaskOwnership checks who may write the result of a task
// that has left the task set: only the actor it was handed to, once, and
// not once the actor has been given a later task.
func TestInterruptedTaskOwnership(t *testing.T) {
	failed := wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: "the task was interrupted"}
	// newInterrupted hands wf-1 to a-1, and interrupts it.
	newInterrupted := func(t *testing.T, objs ...runtime.Object) *harness {
		ts := taskSet(map[string]string{"wf-1": "a-1", "wf-2": "b-1"})
		h := newHarness(t, append(objs, ts)...)
		task, resp := h.nextTask("a-1", time.Second)
		require.NotNil(t, task, resp.body)
		h.interrupt()
		return h
	}
	refused := func(t *testing.T, h *harness, resp response, nodeID, reason string) {
		t.Helper()
		assert.Equal(t, http.StatusConflict, resp.status, resp.body)
		assert.Equal(t, reason, strings.TrimSpace(resp.body))
		assert.False(t, completed(h.result(nodeID)))
	}

	t.Run("its own, once", func(t *testing.T) {
		h := newInterrupted(t)
		resp := h.request(http.MethodPut, taskPath(actor.ProgressPath, "wf-1"), h.token("a-1"), actor.ProgressRequest{Progress: "1/2"}, nil)
		refused(t, h, resp, "wf-1", "task wf-1 is not on offer: its node was fulfilled or retried")
		resp = h.writeResult("a-1", "wf-1", failed)
		require.Equal(t, http.StatusNoContent, resp.status, resp.body)
		assert.Equal(t, wfv1.NodeFailed, h.result("wf-1").Phase)
		resp = h.writeResult("a-1", "wf-1", wfv1.NodeResult{Phase: wfv1.NodeSucceeded})
		assert.Equal(t, http.StatusConflict, resp.status, resp.body)
		assert.Equal(t, wfv1.NodeFailed, h.result("wf-1").Phase)
	})
	t.Run("another actor's", func(t *testing.T) {
		h := newInterrupted(t)
		refused(t, h, h.writeResult("b-1", "wf-1", failed), "wf-1", "task wf-1 is not on offer: its actor has been given task wf-2 since")
		resp := h.request(http.MethodPut, taskPath(actor.ResultPath, "wf-1"), h.tokenIn("team-b", "a-1"), actor.ResultRequest{Result: failed}, nil)
		assert.Equal(t, http.StatusForbidden, resp.status, resp.body)
		assert.False(t, completed(h.result("wf-1")))
	})
	t.Run("never handed out", func(t *testing.T) {
		h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}))
		h.interrupt()
		resp := h.writeResult("a-1", "wf-1", failed)
		assert.Equal(t, http.StatusConflict, resp.status, resp.body)
		assert.Equal(t, "task wf-1 is not on offer, and has no result to write", strings.TrimSpace(resp.body))
	})
	t.Run("a result argo-agent didn't record the actor of", func(t *testing.T) {
		h := newHarness(t, taskSet(nil), existingResult("wf-9", false))
		refused(t, h, h.writeResult("a-1", "wf-9", failed), "wf-9", "task wf-9 is not on offer, and was not handed to actor a-1")
	})
	t.Run("another workflow's", func(t *testing.T) {
		h := newInterrupted(t)
		other := h.result("wf-1").DeepCopy()
		other.Name, other.UID, other.ResourceVersion = "other-1", "uid-other", ""
		other.OwnerReferences[0].UID = "another-uid"
		_, err := h.client.ArgoprojV1alpha1().WorkflowTaskResults(testNamespace).Create(h.ctx, other, metav1.CreateOptions{})
		require.NoError(t, err)
		refused(t, h, h.writeResult("a-1", "other-1", failed), "other-1", "task other-1 is not on offer, and was not handed to actor a-1")
	})
	t.Run("an actor given a later task", func(t *testing.T) {
		h := newInterrupted(t)
		h.updateTaskSet(func(ts *wfv1.WorkflowTaskSet) {
			later := taskSet(map[string]string{"wf-3": "a-1"})
			ts.Spec.Tasks["wf-3"], ts.Spec.ActorDispatch["wf-3"] = later.Spec.Tasks["wf-3"], later.Spec.ActorDispatch["wf-3"]
		})
		task, resp := h.nextTask("a-1", 5*time.Second)
		require.NotNil(t, task, resp.body)
		refused(t, h, h.writeResult("a-1", "wf-1", failed), "wf-1", "task wf-1 is not on offer: its actor has been given task wf-3 since")
	})
	t.Run("an actor the task was taken from", func(t *testing.T) {
		h := newInterrupted(t)
		h.updateTaskSet(func(ts *wfv1.WorkflowTaskSet) {
			later := taskSet(map[string]string{"wf-1": "a-2"})
			ts.Spec.Tasks["wf-1"], ts.Spec.ActorDispatch["wf-1"] = later.Spec.Tasks["wf-1"], later.Spec.ActorDispatch["wf-1"]
		})
		task, resp := h.nextTask("a-2", 5*time.Second)
		require.NotNil(t, task, resp.body)
		h.interrupt()
		refused(t, h, h.writeResult("a-1", "wf-1", failed), "wf-1", "task wf-1 is not on offer, and was not handed to actor a-1")
		resp = h.writeResult("a-2", "wf-1", failed)
		assert.Equal(t, http.StatusNoContent, resp.status, resp.body)
	})
	t.Run("after argo-agent restarted", func(t *testing.T) {
		left := newInterrupted(t).result("wf-1")
		h := newHarness(t, taskSet(nil), left)
		refused(t, h, h.writeResult("b-1", "wf-1", failed), "wf-1", "task wf-1 is not on offer, and was not handed to actor b-1")
		resp := h.writeResult("a-1", "wf-1", failed)
		assert.Equal(t, http.StatusNoContent, resp.status, resp.body)
	})
}

// TestHandedOutRecordBounded checks that a task whose outputs are too large
// to record on its result is handed out all the same, and can still report
// its end once interrupted, without its outputs.
func TestHandedOutRecordBounded(t *testing.T) {
	ts := taskSet(map[string]string{"wf-1": "a-1"})
	tmpl := ts.Spec.Tasks["wf-1"]
	tmpl.Outputs.Parameters = []wfv1.Parameter{{Name: "p", Description: wfv1.AnyStringPtr(strings.Repeat("x", 300<<10)), ValueFrom: &wfv1.ValueFrom{Path: "/tmp/p"}}}
	tmpl.Container = &apiv1.Container{Command: []string{"true"}}
	ts.Spec.Tasks["wf-1"] = tmpl
	h := newHarness(t, ts)
	task, resp := h.nextTask("a-1", time.Second)
	require.NotNil(t, task, resp.body)
	var size int
	for k, v := range h.result("wf-1").Annotations {
		size += len(k) + len(v)
	}
	assert.Less(t, size, 256<<10, "the API server's limit on annotations")
	h.interrupt()
	resp = h.writeResult("a-1", "wf-1", wfv1.NodeResult{Phase: wfv1.NodeFailed, Outputs: &wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "p", Value: wfv1.AnyStringPtr("v")}}}})
	require.Equal(t, http.StatusNoContent, resp.status, resp.body)
	final := h.result("wf-1")
	assert.Equal(t, "true", final.Labels[common.LabelKeyReportOutputsCompleted])
	assert.Equal(t, wfv1.NodeFailed, final.Phase)
	// The record left the outputs out, so none is taken.
	if final.Outputs != nil {
		assert.Empty(t, final.Outputs.Parameters)
	}
}
