package actoragent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argofake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/actor"
)

const (
	testNamespace = "my-ns"
	testWorkflow  = "my-wf"
	testUID       = "wf-uid"
	testAtespace  = "team-a"
)

var testAudience = "argo-agent:" + testUID

// harness is an actor listener on a fake API server, trusting a test
// issuer.
type harness struct {
	t *testing.T
	//nolint:containedctx // the test's, for its requests
	ctx    context.Context
	client *argofake.Clientset
	issuer *testIssuer
	server *Server
	url    string
}

func newHarness(t *testing.T, objs ...runtime.Object) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	client := argofake.NewClientset(objs...)
	// As the API server, give each created result a UID and creation time.
	client.PrependReactor("create", "workflowtaskresults", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject().(*wfv1.WorkflowTaskResult)
		obj.UID = types.UID("uid-" + obj.Name)
		obj.CreationTimestamp = metav1.Now()
		return false, nil, nil
	})
	issuer := newTestIssuer(t)
	auth, err := newJWTAuthenticator(issuer.url(), issuer.trustBundle, testAudience)
	require.NoError(t, err)
	// The fake clientset's watches don't resume from the list's resource
	// version: wait for both watches, so no change is missed.
	var watching sync.WaitGroup
	watching.Add(2)
	s := newServer(Config{
		Namespace:    testNamespace,
		WorkflowName: testWorkflow,
		WorkflowUID:  testUID,
		InstanceID:   "my-instance",
		Client:       client,
		KubeClient:   kubefake.NewClientset(),
	}, auth, watching.Done)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(t, s.Serve(ctx, listener))
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	watching.Wait()
	select {
	case <-s.synced:
	case <-time.After(10 * time.Second):
		t.Fatal("the store's caches never filled")
	}
	return &harness{t: t, ctx: ctx, client: client, issuer: issuer, server: s, url: "http://" + listener.Addr().String()}
}

// token is a valid token for the actor, in testAtespace.
func (h *harness) token(actorName string) string {
	return h.tokenIn(testAtespace, actorName)
}

// tokenIn is a valid token for the actor of atespace.
func (h *harness) tokenIn(atespace, actorName string) string {
	return h.issuer.token(h.t, tokenClaims{
		issuer:   h.issuer.url(),
		subject:  "actor/" + atespace + "/" + actorName,
		audience: testAudience,
		expiry:   time.Now().Add(5 * time.Minute),
	})
}

// response is an answer to a request.
type response struct {
	status int
	body   string
}

// request sends a request as an executor does, with token as the token the
// gateway put in place of the placeholder.
func (h *harness) request(method, path, token string, body any, header http.Header) response {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(h.t, err)
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(h.ctx, method, h.url+path, reader)
	require.NoError(h.t, err)
	req.Header.Set(actor.ProtocolHeader, actor.ProtocolVersion)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	maps.Copy(req.Header, header)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(h.t, err)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	require.NoError(h.t, err)
	return response{status: resp.StatusCode, body: string(data)}
}

func taskPath(pattern, nodeID string) string {
	return strings.ReplaceAll(pattern, actor.NodeIDPlaceholder, nodeID)
}

// nextTask long-polls, as actorName, for up to wait.
func (h *harness) nextTask(actorName string, wait time.Duration) (*actor.Task, response) {
	h.t.Helper()
	resp := h.request(http.MethodGet, actor.TaskPath+"?"+actor.WaitParam+"="+wait.String(), h.token(actorName), nil, nil)
	if resp.status != http.StatusOK {
		return nil, resp
	}
	var task actor.Task
	require.NoError(h.t, json.Unmarshal([]byte(resp.body), &task))
	return &task, resp
}

func (h *harness) writeResult(actorName, nodeID string, result wfv1.NodeResult) response {
	h.t.Helper()
	return h.request(http.MethodPut, taskPath(actor.ResultPath, nodeID), h.token(actorName), actor.ResultRequest{Result: result}, nil)
}

func (h *harness) result(nodeID string) *wfv1.WorkflowTaskResult {
	h.t.Helper()
	r, err := h.client.ArgoprojV1alpha1().WorkflowTaskResults(testNamespace).Get(h.ctx, nodeID, metav1.GetOptions{})
	require.NoError(h.t, err)
	return r
}

func (h *harness) updateTaskSet(mutate func(*wfv1.WorkflowTaskSet)) {
	h.t.Helper()
	taskSets := h.client.ArgoprojV1alpha1().WorkflowTaskSets(testNamespace)
	ts, err := taskSets.Get(h.ctx, testWorkflow, metav1.GetOptions{})
	require.NoError(h.t, err)
	mutate(ts)
	_, err = taskSets.Update(h.ctx, ts, metav1.UpdateOptions{})
	require.NoError(h.t, err)
}

// taskSet is the workflow's task set, with a container task per node,
// dispatched to the named actor.
func taskSet(dispatch map[string]string) *wfv1.WorkflowTaskSet {
	ts := &wfv1.WorkflowTaskSet{
		ObjectMeta: metav1.ObjectMeta{Name: testWorkflow, Namespace: testNamespace},
		Spec: wfv1.WorkflowTaskSetSpec{
			Tasks:         map[string]wfv1.Template{},
			ActorDispatch: map[string]wfv1.ActorTask{},
		},
	}
	for nodeID, actorName := range dispatch {
		ts.Spec.Tasks[nodeID] = wfv1.Template{Name: "tmpl-" + nodeID, Container: &apiv1.Container{Image: "my-image", Command: []string{"true"}}}
		ts.Spec.ActorDispatch[nodeID] = wfv1.ActorTask{ActorName: actorName, Scope: testAtespace}
	}
	return ts
}

// existingResult is a result an earlier argo-agent created at
// createdAt.
func existingResult(nodeID string, createdAt time.Time, complete bool) *wfv1.WorkflowTaskResult {
	r := common.NewTaskResult(testNamespace, nodeID, testWorkflow, testUID, "")
	r.UID = types.UID("uid-" + nodeID)
	r.CreationTimestamp = metav1.NewTime(createdAt)
	if complete {
		r.Labels[common.LabelKeyReportOutputsCompleted] = "true"
		r.Phase = wfv1.NodeSucceeded
	}
	return r
}

func TestTokenChecks(t *testing.T) {
	h := newHarness(t, taskSet(nil))
	valid := tokenClaims{
		issuer:   h.issuer.url(),
		subject:  "actor/" + testAtespace + "/a-1",
		audience: testAudience,
		expiry:   time.Now().Add(5 * time.Minute),
	}
	other := newTestIssuer(t)
	tests := []struct {
		name   string
		token  func() string
		status int
		msg    string
	}{
		{"valid", func() string { return h.issuer.token(t, valid) }, http.StatusNoContent, ""},
		{"no token", func() string { return "" }, http.StatusUnauthorized, "no actor token"},
		{"another workflow's audience", func() string {
			c := valid
			c.audience = "argo-agent:another-uid"
			return h.issuer.token(t, c)
		}, http.StatusUnauthorized, "expected audience"},
		{"another issuer", func() string {
			c := valid
			c.issuer = other.url()
			return other.token(t, c)
		}, http.StatusUnauthorized, "not valid"},
		{"another issuer's key", func() string { return other.token(t, valid) }, http.StatusUnauthorized, "not valid"},
		{"expired", func() string {
			c := valid
			c.expiry = time.Now().Add(-time.Minute)
			return h.issuer.token(t, c)
		}, http.StatusUnauthorized, "expired"},
		{"not an actor", func() string {
			c := valid
			c.subject = "system:serviceaccount:my-ns:default"
			return h.issuer.token(t, c)
		}, http.StatusUnauthorized, "doesn't name an actor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.request(http.MethodGet, actor.TaskPath, tt.token(), nil, nil)
			assert.Equal(t, tt.status, resp.status, resp.body)
			assert.Contains(t, resp.body, tt.msg)
		})
	}
}

func TestProtocolVersionChecked(t *testing.T) {
	h := newHarness(t, taskSet(nil))
	tests := []struct {
		version string
		msg     string
	}{
		{"", "has no X-Argo-Actor-Protocol header"},
		{"0", "actor executor speaks protocol 0, which this argo-agent no longer supports; re-create the actor"},
		{"2", "actor executor speaks protocol 2, which is newer than this argo-agent's protocol 1"},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			resp := h.request(http.MethodGet, actor.TaskPath, h.token("a-1"), nil, http.Header{actor.ProtocolHeader: {tt.version}})
			assert.Equal(t, http.StatusBadRequest, resp.status)
			assert.Contains(t, resp.body, tt.msg)
		})
	}
}

// TestTokenStripped checks that nothing past the token check sees the
// token, so nothing can forward it.
func TestTokenStripped(t *testing.T) {
	h := newHarness(t, taskSet(nil))
	var seen http.Header
	var caller identity
	handler := h.server.handle(func(w http.ResponseWriter, r *http.Request, id identity) error {
		seen, caller = r.Header.Clone(), id
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, actor.TaskPath, nil)
	require.NoError(t, err)
	req.Header.Set(actor.ProtocolHeader, actor.ProtocolVersion)
	req.Header.Set("Authorization", "Bearer "+h.token("a-1"))
	w := &recorder{header: http.Header{}}
	handler(w, req)
	assert.Equal(t, http.StatusNoContent, w.status)
	assert.Empty(t, seen.Values("Authorization"))
	assert.Equal(t, identity{atespace: testAtespace, name: "a-1"}, caller)
}

type recorder struct {
	header http.Header
	status int
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(status int)      { r.status = status }

// TestHandOut checks that an actor gets only its own tasks, each until its
// result is written, and that each task's result is created as it is
// handed out.
func TestHandOut(t *testing.T) {
	ts := taskSet(map[string]string{
		"wf-10": "a-1",
		"wf-2":  "a-1",
		"wf-1":  "a-1",
		"wf-7":  "a-1",
		"wf-3":  "b-1",
	})
	h := newHarness(t, ts)
	var got []string
	for range 4 {
		task, resp := h.nextTask("a-1", time.Second)
		require.NotNil(t, task, resp.body)
		got = append(got, task.NodeID)
		assert.Equal(t, "tmpl-"+task.NodeID, task.Template.Name)
		assert.Equal(t, testWorkflow, task.WorkflowName)
		assert.Equal(t, types.UID(testUID), task.WorkflowUID)

		r := h.result(task.NodeID)
		assert.Equal(t, testWorkflow, r.Labels[common.LabelKeyWorkflow])
		assert.Equal(t, "false", r.Labels[common.LabelKeyReportOutputsCompleted])
		assert.Equal(t, "my-instance", r.Labels[common.LabelKeyControllerInstanceID])
		require.Len(t, r.OwnerReferences, 1)
		assert.Equal(t, types.UID(testUID), r.OwnerReferences[0].UID)

		// The same task is offered until its result is written.
		again, _ := h.nextTask("a-1", time.Second)
		require.NotNil(t, again)
		assert.Equal(t, task.NodeID, again.NodeID)
		resp = h.writeResult("a-1", task.NodeID, wfv1.NodeResult{Phase: wfv1.NodeSucceeded})
		require.Equal(t, http.StatusNoContent, resp.status, resp.body)
		require.Eventually(t, func() bool { return completed(h.server.store.cachedResult(task.NodeID)) }, 5*time.Second, 10*time.Millisecond)
	}
	assert.ElementsMatch(t, []string{"wf-10", "wf-2", "wf-7", "wf-1"}, got, "not b-1's task")

	task, resp := h.nextTask("a-1", 100*time.Millisecond)
	assert.Nil(t, task)
	assert.Equal(t, http.StatusNoContent, resp.status)
}

// TestScopeChecked checks that a task is handed only to the actor of its
// name in the scope it was dispatched to, and only that actor may write its
// result.
func TestScopeChecked(t *testing.T) {
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}))
	resp := h.request(http.MethodGet, actor.TaskPath+"?"+actor.WaitParam+"=100ms", h.tokenIn("team-b", "a-1"), nil, nil)
	assert.Equal(t, http.StatusNoContent, resp.status, "a-1 of another atespace gets no task")

	resp = h.request(http.MethodPut, taskPath(actor.ResultPath, "wf-1"), h.tokenIn("team-b", "a-1"), actor.ResultRequest{Result: wfv1.NodeResult{Phase: wfv1.NodeSucceeded}}, nil)
	assert.Equal(t, http.StatusConflict, resp.status)
	assert.Contains(t, resp.body, "is not actor a-1's")

	task, resp := h.nextTask("a-1", time.Second)
	require.NotNil(t, task, resp.body)
	assert.Equal(t, "wf-1", task.NodeID)
}

// TestLongPollWaitsForDispatch checks that a task dispatched while the
// actor waits is handed out at once.
func TestLongPollWaitsForDispatch(t *testing.T) {
	h := newHarness(t, taskSet(nil))
	got := make(chan *actor.Task, 1)
	go func() {
		task, _ := h.nextTask("a-1", 5*time.Second)
		got <- task
	}()
	time.Sleep(100 * time.Millisecond)
	h.updateTaskSet(func(ts *wfv1.WorkflowTaskSet) { *ts = *taskSet(map[string]string{"wf-1": "a-1"}) })
	select {
	case task := <-got:
		require.NotNil(t, task)
		assert.Equal(t, "wf-1", task.NodeID)
	case <-time.After(4 * time.Second):
		t.Fatal("the task was not handed out while the actor waited")
	}
}

func TestTaskDeadlines(t *testing.T) {
	// The results were created long ago, by an earlier argo-agent: the
	// deadline does not count from them.
	createdAt := time.Now().Add(-3 * time.Hour)
	later := metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
	ts := taskSet(map[string]string{"none": "a-1", "deadline": "a-2"})
	ts.Spec.ActorDispatch["deadline"] = wfv1.ActorTask{
		ActorName:                 "a-2",
		Scope:                     testAtespace,
		Deadline:                  &later,
		IncludeScriptOutput:       true,
		GracePeriod:               &metav1.Duration{Duration: 7 * time.Second},
		TraceContext:              map[string]string{"traceparent": "00-abc-def-01"},
		ProgressPatchTickDuration: &metav1.Duration{Duration: time.Second},
		ProgressFileTickDuration:  &metav1.Duration{Duration: 2 * time.Second},
	}
	h := newHarness(t, ts, existingResult("none", createdAt, false), existingResult("deadline", createdAt, false))

	task, _ := h.nextTask("a-1", time.Second)
	require.NotNil(t, task)
	assert.Nil(t, task.Deadline, "no deadline")

	// The controller's absolute deadline is passed as is.
	task, _ = h.nextTask("a-2", time.Second)
	require.NotNil(t, task)
	assert.Equal(t, later.Time, task.Deadline.Time)
	assert.True(t, task.IncludeScriptOutput)
	assert.Equal(t, 7*time.Second, task.GracePeriod.Duration)
	assert.Equal(t, map[string]string{"traceparent": "00-abc-def-01"}, task.TraceContext)
	assert.Equal(t, time.Second, task.ProgressPatchTickDuration.Duration)
	assert.Equal(t, 2*time.Second, task.ProgressFileTickDuration.Duration)
}

// TestRestartRebuildsOffer starts argo-agent on a task set and results an
// earlier argo-agent left: an unfinished task is offered again, with its
// existing result, and a finished one isn't.
func TestRestartRebuildsOffer(t *testing.T) {
	createdAt := time.Now().Add(-time.Minute)
	h := newHarness(t,
		taskSet(map[string]string{"done": "a-1", "running": "a-1"}),
		existingResult("done", createdAt, true),
		existingResult("running", createdAt, false),
	)
	task, resp := h.nextTask("a-1", time.Second)
	require.NotNil(t, task, resp.body)
	assert.Equal(t, "running", task.NodeID)
	assert.Equal(t, types.UID("uid-running"), h.result("running").UID, "the existing result is kept")

	resp = h.writeResult("a-1", "running", wfv1.NodeResult{Phase: wfv1.NodeSucceeded})
	assert.Equal(t, http.StatusNoContent, resp.status, resp.body)
	require.Eventually(t, func() bool { return completed(h.server.store.cachedResult("running")) }, 5*time.Second, 10*time.Millisecond)
	task, _ = h.nextTask("a-1", 100*time.Millisecond)
	assert.Nil(t, task)
}

func TestResultWritten(t *testing.T) {
	ts := taskSet(map[string]string{"wf-1": "a-1"})
	tmpl := ts.Spec.Tasks["wf-1"]
	tmpl.Outputs.Parameters = []wfv1.Parameter{{Name: "p", ValueFrom: &wfv1.ValueFrom{Path: "/tmp/p"}}}
	ts.Spec.Tasks["wf-1"] = tmpl
	h := newHarness(t, ts)
	_, _ = h.nextTask("a-1", time.Second)
	exitCode := "1"
	resp := h.writeResult("a-1", "wf-1", wfv1.NodeResult{
		Phase:    wfv1.NodeFailed,
		Message:  "main: Error (exit code 1)",
		Outputs:  &wfv1.Outputs{ExitCode: &exitCode, Parameters: []wfv1.Parameter{{Name: "p", Value: wfv1.AnyStringPtr("v")}}},
		Progress: "1/2",
	})
	require.Equal(t, http.StatusNoContent, resp.status, resp.body)
	r := h.result("wf-1")
	assert.Equal(t, "true", r.Labels[common.LabelKeyReportOutputsCompleted])
	assert.Equal(t, wfv1.NodeFailed, r.Phase)
	assert.Equal(t, "main: Error (exit code 1)", r.Message)
	require.NotNil(t, r.Outputs)
	assert.Equal(t, "1", *r.Outputs.ExitCode)
	assert.Equal(t, "v", r.Outputs.Parameters[0].Value.String())
	assert.Equal(t, wfv1.Progress("1/2"), r.Progress)
}

func TestResultRefused(t *testing.T) {
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1", "wf-2": "a-1", "z-never": "a-1"}))
	_, _ = h.nextTask("a-1", time.Second)
	_, _ = h.nextTask("a-1", time.Second) // still wf-1: its result isn't written
	succeeded := wfv1.NodeResult{Phase: wfv1.NodeSucceeded}

	resp := h.writeResult("b-1", "wf-1", succeeded)
	assert.Equal(t, http.StatusConflict, resp.status)
	assert.Contains(t, resp.body, "is not actor b-1's")

	resp = h.writeResult("a-1", "gone", succeeded)
	assert.Equal(t, http.StatusConflict, resp.status)
	assert.Contains(t, resp.body, "is not on offer")

	resp = h.writeResult("a-1", "z-never", succeeded)
	assert.Equal(t, http.StatusConflict, resp.status)
	assert.Contains(t, resp.body, "has no result to write")

	resp = h.writeResult("a-1", "wf-1", wfv1.NodeResult{Phase: wfv1.NodeRunning})
	assert.Equal(t, http.StatusBadRequest, resp.status)
	assert.Contains(t, resp.body, "must have a final phase")

	resp = h.writeResult("a-1", "wf-1", succeeded)
	require.Equal(t, http.StatusNoContent, resp.status, resp.body)
	// A late result can't overwrite the first.
	resp = h.writeResult("a-1", "wf-1", wfv1.NodeResult{Phase: wfv1.NodeFailed})
	assert.Equal(t, http.StatusConflict, resp.status)
	assert.Contains(t, resp.body, "already fulfilled")
	assert.Equal(t, wfv1.NodeSucceeded, h.result("wf-1").Phase)

	// A retried node: the controller removed the old attempt.
	h.updateTaskSet(func(ts *wfv1.WorkflowTaskSet) { delete(ts.Spec.ActorDispatch, "wf-2") })
	require.Eventually(t, func() bool {
		_, _, ok := h.server.store.dispatched("wf-2")
		return !ok
	}, 5*time.Second, 10*time.Millisecond)
	resp = h.writeResult("a-1", "wf-2", succeeded)
	assert.Equal(t, http.StatusConflict, resp.status)
	assert.Contains(t, resp.body, "is not on offer")
}

func TestProgressRelayed(t *testing.T) {
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}))
	_, _ = h.nextTask("a-1", time.Second)
	resp := h.request(http.MethodPut, taskPath(actor.ProgressPath, "wf-1"), h.token("a-1"), actor.ProgressRequest{Progress: "3/4"}, nil)
	require.Equal(t, http.StatusNoContent, resp.status, resp.body)
	r := h.result("wf-1")
	assert.Equal(t, wfv1.Progress("3/4"), r.Progress)
	assert.Equal(t, "false", r.Labels[common.LabelKeyReportOutputsCompleted])

	resp = h.request(http.MethodPut, taskPath(actor.ProgressPath, "wf-1"), h.token("a-1"), actor.ProgressRequest{Progress: "lots"}, nil)
	assert.Equal(t, http.StatusBadRequest, resp.status)
	resp = h.request(http.MethodPut, taskPath(actor.ProgressPath, "wf-1"), h.token("b-1"), actor.ProgressRequest{Progress: "1/4"}, nil)
	assert.Equal(t, http.StatusConflict, resp.status)
}

// TestInterruptRelayed checks that the control long poll answers 410 Gone
// as soon as the controller interrupts the task by taking it out of the
// task set.
func TestInterruptRelayed(t *testing.T) {
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}))
	_, _ = h.nextTask("a-1", time.Second)
	control := func(actorName string, wait time.Duration) response {
		return h.request(http.MethodGet, taskPath(actor.ControlPath, "wf-1")+"?"+actor.WaitParam+"="+wait.String(), h.token(actorName), nil, nil)
	}

	resp := control("a-1", 100*time.Millisecond)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	assert.JSONEq(t, `{}`, resp.body)

	resp = control("b-1", 100*time.Millisecond)
	assert.Equal(t, http.StatusNotFound, resp.status)

	// A label on the task's result is not an interrupt.
	r := h.result("wf-1")
	r.Labels[common.LabelKeyInterrupt] = "true"
	_, err := h.client.ArgoprojV1alpha1().WorkflowTaskResults(testNamespace).Update(h.ctx, r, metav1.UpdateOptions{})
	require.NoError(t, err)
	resp = control("a-1", 200*time.Millisecond)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	assert.JSONEq(t, `{}`, resp.body)

	got := make(chan response, 1)
	start := time.Now()
	go func() { got <- control("a-1", 5*time.Second) }()
	time.Sleep(100 * time.Millisecond)
	h.updateTaskSet(func(ts *wfv1.WorkflowTaskSet) { delete(ts.Spec.ActorDispatch, "wf-1") })
	select {
	case resp := <-got:
		assert.Equal(t, http.StatusGone, resp.status, resp.body)
		assert.Less(t, time.Since(start), 4*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("the interrupt was not relayed")
	}
}
