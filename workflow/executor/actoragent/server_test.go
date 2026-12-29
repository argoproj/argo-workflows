package actoragent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argofake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/fakesubstrate"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/actor"
)

const (
	testNamespace = "my-ns"
	testWorkflow  = "my-wf"
	testUID       = "wf-uid"
	// testAtespace is the atespace of the workflow's actors: its namespace.
	testAtespace = testNamespace
)

var testAudience = "argo-agent:" + testUID

// harness is an actor listener on a fake API server, trusting a test
// issuer.
type harness struct {
	t *testing.T
	//nolint:containedctx // the test's, for its requests
	ctx    context.Context
	client *argofake.Clientset
	issuer *fakesubstrate.Issuer
	server *Server
	url    string
}

// newTestServer is an actor listener on client, and the issuer it trusts.
func newTestServer(t *testing.T, client *argofake.Clientset) (*Server, *fakesubstrate.Issuer) {
	t.Helper()
	issuer, _, trustBundle := fakesubstrate.StartIssuer(t)
	s, err := New(Config{
		Namespace:         testNamespace,
		WorkflowName:      testWorkflow,
		WorkflowUID:       testUID,
		InstanceID:        "my-instance",
		IssuerURL:         issuer.URL,
		TrustBundle:       trustBundle,
		Audience:          testAudience,
		Client:            client,
		KubeClient:        kubefake.NewClientset(),
		SignedURLLifetime: config.DefaultActorsSignedURLLifetime,
	})
	require.NoError(t, err)
	return s, issuer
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
	// The fake clientset's watches don't resume from the list's resource
	// version: wait for both watches, so no change is missed.
	var watching sync.WaitGroup
	watching.Add(2)
	var watched sync.Map
	client.PrependWatchReactor("*", func(action k8stesting.Action) (bool, watch.Interface, error) {
		var opts metav1.ListOptions
		if a, ok := action.(k8stesting.WatchActionImpl); ok {
			opts = a.ListOptions
		}
		w, watchErr := client.Tracker().Watch(action.GetResource(), action.GetNamespace(), opts)
		if watchErr != nil {
			return false, nil, watchErr
		}
		if _, again := watched.LoadOrStore(action.GetResource().Resource, true); !again {
			watching.Done()
		}
		return true, w, nil
	})
	s, issuer := newTestServer(t, client)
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
	return sign(h.t, h.issuer, h.issuer.Claims(atespace, actorName, testAudience, 5*time.Minute))
}

func sign(t *testing.T, issuer *fakesubstrate.Issuer, claims jwt.Claims) string {
	t.Helper()
	token, err := issuer.Sign(claims)
	require.NoError(t, err)
	return token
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
		ts.Spec.ActorDispatch[nodeID] = wfv1.ActorTask{ActorName: actorName}
	}
	return ts
}

// existingResult is a result an earlier argo-agent created.
func existingResult(nodeID string, complete bool) *wfv1.WorkflowTaskResult {
	r := common.NewTaskResult(testNamespace, nodeID, testWorkflow, testUID, "")
	r.UID = types.UID("uid-" + nodeID)
	if complete {
		r.Labels[common.LabelKeyReportOutputsCompleted] = "true"
		r.Phase = wfv1.NodeSucceeded
	}
	return r
}

func TestTokenChecks(t *testing.T) {
	h := newHarness(t, taskSet(nil))
	valid := h.issuer.Claims(testAtespace, "a-1", testAudience, 5*time.Minute)
	other, _, _ := fakesubstrate.StartIssuer(t)
	tests := []struct {
		name   string
		token  func() string
		status int
		msg    string
	}{
		{"valid", func() string { return sign(t, h.issuer, valid) }, http.StatusNoContent, ""},
		{"no token", func() string { return "" }, http.StatusUnauthorized, "no actor token"},
		{"another workflow's audience", func() string {
			c := valid
			c.Audience = jwt.Audience{"argo-agent:another-uid"}
			return sign(t, h.issuer, c)
		}, http.StatusUnauthorized, "expected audience"},
		{"another issuer", func() string {
			c := valid
			c.Issuer = other.URL
			return sign(t, other, c)
		}, http.StatusUnauthorized, "not valid"},
		{"another issuer, the right key", func() string {
			c := valid
			c.Issuer = other.URL
			return sign(t, h.issuer, c)
		}, http.StatusUnauthorized, "issued by a different provider"},
		{"another issuer's key", func() string { return sign(t, other, valid) }, http.StatusUnauthorized, "not valid"},
		{"expired", func() string {
			c := valid
			c.Expiry = jwt.NewNumericDate(time.Now().Add(-time.Minute))
			return sign(t, h.issuer, c)
		}, http.StatusUnauthorized, "expired"},
		{"not an actor", func() string {
			c := valid
			c.Subject = "system:serviceaccount:my-ns:default"
			return sign(t, h.issuer, c)
		}, http.StatusUnauthorized, "doesn't name an actor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.request(http.MethodGet, actor.TaskPath+"?"+actor.WaitParam+"=0s", tt.token(), nil, nil)
			assert.Equal(t, tt.status, resp.status, resp.body)
			assert.Contains(t, resp.body, tt.msg)
		})
	}
}

// serve answers a request of actor a-1 in the test's own goroutine.
func (h *harness) serve(method, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequestWithContext(h.ctx, method, path, strings.NewReader(body))
	req.Header.Set(actor.ProtocolHeader, actor.ProtocolVersion)
	req.Header.Set("Authorization", "Bearer "+h.token("a-1"))
	w := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(w, req)
	return w
}

// TestIssuerUnreachable checks that a token that can't be checked yet is
// answered 503, which the executor tries again, not refused.
func TestIssuerUnreachable(t *testing.T) {
	h := newHarness(t, taskSet(nil))
	down, server, trustBundle := fakesubstrate.StartIssuer(t)
	server.Close()
	auth, err := newJWTAuthenticator(down.URL, trustBundle, testAudience)
	require.NoError(t, err)
	h.server.auth = auth
	w := h.serve(http.MethodGet, actor.TaskPath, "")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "failed to discover the actor token issuer's keys")
}

// TestIssuerDiscoveryRetried checks that a failed discovery of the issuer's
// keys is tried again by the next request, and that a request waiting for a
// discovery that hangs gives up when it ends, as does every other request
// that comes meanwhile, instead of queueing behind it, while the discovery
// goes on for the requests still waiting.
func TestIssuerDiscoveryRetried(t *testing.T) {
	var down atomic.Bool
	hold := make(chan struct{})
	var holding atomic.Bool
	held := make(chan struct{}, 1)
	issuer, _, trustBundle := fakesubstrate.StartIssuerBehind(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case down.Load():
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			case holding.Load():
				select {
				case held <- struct{}{}:
				default:
				}
				<-hold
			}
			next.ServeHTTP(w, r)
		})
	})
	release := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	auth, err := newJWTAuthenticator(issuer.URL, trustBundle, testAudience)
	require.NoError(t, err)
	ctx := logging.TestContext(t.Context())
	token := "Bearer " + sign(t, issuer, issuer.Claims(testAtespace, "a-1", testAudience, 5*time.Minute))

	down.Store(true)
	_, err = auth.authenticate(ctx, token)
	var se *statusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusServiceUnavailable, se.status)
	assert.Contains(t, err.Error(), "failed to discover the actor token issuer's keys")

	down.Store(false)
	holding.Store(true)
	type authenticated struct {
		id  identity
		err error
	}
	authenticate := func(ctx context.Context) <-chan authenticated {
		done := make(chan authenticated, 1)
		go func() {
			id, authErr := auth.authenticate(ctx, token)
			done <- authenticated{id, authErr}
		}()
		return done
	}
	shortRequest := func() <-chan authenticated {
		reqCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		t.Cleanup(cancel)
		return authenticate(reqCtx)
	}
	// The first request starts the discovery, which hangs.
	first := shortRequest()
	<-held
	waiting := authenticate(ctx)
	for _, req := range []<-chan authenticated{first, shortRequest()} {
		select {
		case r := <-req:
			require.ErrorIs(t, r.err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			t.Fatal("a request queued behind the discovery")
		}
	}
	select {
	case r := <-waiting:
		t.Fatalf("the discovery ended with the request that started it: %v", r.err)
	case <-time.After(200 * time.Millisecond):
	}
	holding.Store(false)
	release()
	r := <-waiting
	require.NoError(t, r.err)
	assert.Equal(t, identity{atespace: testAtespace, name: "a-1"}, r.id)
	id, err := auth.authenticate(ctx, token)
	require.NoError(t, err)
	assert.Equal(t, identity{atespace: testAtespace, name: "a-1"}, id)
}

// TestIssuerKeyRotated checks that a token signed with the issuer's new key
// verifies once the issuer has rotated its keys after argo-agent read them.
func TestIssuerKeyRotated(t *testing.T) {
	issuer, _, trustBundle := fakesubstrate.StartIssuer(t)
	auth, err := newJWTAuthenticator(issuer.URL, trustBundle, testAudience)
	require.NoError(t, err)
	ctx := logging.TestContext(t.Context())
	claims := issuer.Claims(testAtespace, "a-1", testAudience, 5*time.Minute)
	_, err = auth.authenticate(ctx, "Bearer "+sign(t, issuer, claims))
	require.NoError(t, err)
	require.NoError(t, issuer.Rotate())
	_, err = auth.authenticate(ctx, "Bearer "+sign(t, issuer, claims))
	require.NoError(t, err)
}

// TestRequestTooLarge checks that argo-agent reads no more of a request
// than actor.MaxBodyBytes.
func TestRequestTooLarge(t *testing.T) {
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}))
	_, _ = h.nextTask("a-1", time.Second)
	body := `{"result":{"phase":"Succeeded","message":"` + strings.Repeat("x", actor.MaxBodyBytes) + `"}}`
	w := h.serve(http.MethodPut, taskPath(actor.ResultPath, "wf-1"), body)
	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	assert.False(t, completed(h.result("wf-1")))
}

// TestLongPollWaitCapped checks that no executor can have a long poll held
// longer than maxWait.
func TestLongPollWaitCapped(t *testing.T) {
	for asked, want := range map[string]time.Duration{"0s": 0, "30s": 30 * time.Second, "1h": maxWait} {
		wait, err := (&Server{}).waitParam(httptest.NewRequestWithContext(t.Context(), http.MethodGet, actor.TaskPath+"?"+actor.WaitParam+"="+asked, nil))
		require.NoError(t, err)
		assert.Equal(t, want, wait)
	}
}

// TestReplacedResultNotWritten checks that a result written for one task
// result leaves alone another one that has since taken its name.
func TestReplacedResultNotWritten(t *testing.T) {
	h := newHarness(t, taskSet(nil), existingResult("wf-1", false))
	h.failedTestsInvalid()
	succeeded := wfv1.NodeResult{Phase: wfv1.NodeSucceeded}
	require.ErrorIs(t, h.server.store.completeResult(h.ctx, "wf-1", "uid-replaced", succeeded), errStale)
	assert.False(t, completed(h.result("wf-1")))
	require.NoError(t, h.server.store.completeResult(h.ctx, "wf-1", "uid-wf-1", succeeded))
	assert.True(t, completed(h.result("wf-1")))
}

// TestCompletedResultNotWritten checks that a write to a task result that
// has been completed since leaves it as it is.
func TestCompletedResultNotWritten(t *testing.T) {
	h := newHarness(t, taskSet(nil), existingResult("wf-1", true))
	h.failedTestsInvalid()
	failed := wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: "too late"}
	require.ErrorIs(t, h.server.store.completeResult(h.ctx, "wf-1", "uid-wf-1", failed), errStale)
	require.ErrorIs(t, h.server.store.patchProgress(h.ctx, "wf-1", "uid-wf-1", "1/2"), errStale)
	r := h.result("wf-1")
	assert.Equal(t, wfv1.NodeSucceeded, r.Phase)
	assert.Empty(t, r.Message)
	assert.Empty(t, r.Progress)
}

// TestStoreReadsOnlyItsWorkflow checks that the store caches only its own
// workflow's task results.
func TestStoreReadsOnlyItsWorkflow(t *testing.T) {
	other := common.NewTaskResult(testNamespace, "other-1", "other-wf", "other-uid", "")
	h := newHarness(t, taskSet(nil), existingResult("wf-1", false), other)
	assert.NotNil(t, h.server.store.cachedResult("wf-1"))
	assert.Nil(t, h.server.store.cachedResult("other-1"))
}

// failedTestsInvalid makes the fake API server report a JSON patch whose
// tests fail as Invalid, as the API server does.
func (h *harness) failedTestsInvalid() {
	results := h.client.Tracker()
	h.client.PrependReactor("patch", "workflowtaskresults", func(action k8stesting.Action) (bool, runtime.Object, error) {
		handled, obj, err := k8stesting.ObjectReaction(results)(action)
		if err != nil {
			err = apierr.NewInvalid(wfv1.SchemeGroupVersion.WithKind("WorkflowTaskResult").GroupKind(), action.(k8stesting.PatchAction).GetName(), nil)
		}
		return handled, obj, err
	})
}

func TestProtocolVersionChecked(t *testing.T) {
	h := newHarness(t, taskSet(nil))
	tests := []struct {
		version string
		msg     string
	}{
		{"", "has no X-Argo-Actor-Protocol header"},
		{"0", "actor executor speaks protocol 0, not this argo-agent's protocol 1; re-create the actor with this release's executor"},
		{"2", "actor executor speaks protocol 2, not this argo-agent's protocol 1; re-create the actor with this release's executor"},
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

// TestRequestWaitForCachesBounded checks that a request waits for the
// store's caches no longer than syncWait, and is then answered 503, which
// the executor tries again, rather than held while the API server can't be
// read.
func TestRequestWaitForCachesBounded(t *testing.T) {
	old := syncWait
	syncWait = 100 * time.Millisecond
	t.Cleanup(func() { syncWait = old })
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	client := argofake.NewClientset()
	client.PrependReactor("list", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierr.NewServiceUnavailable("unreachable")
	})
	s, issuer := newTestServer(t, client)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	h := &harness{t: t, ctx: ctx, server: s, issuer: issuer, url: "http://" + listener.Addr().String()}
	start := time.Now()
	resp := h.request(http.MethodGet, actor.TaskPath, h.token("a-1"), nil, nil)
	assert.Equal(t, http.StatusServiceUnavailable, resp.status)
	assert.Equal(t, "argo-agent has not read the workflow's task set yet", strings.TrimSpace(resp.body))
	assert.Less(t, time.Since(start), 5*time.Second)
}

// TestServeFailsIfCachesNeverFill checks that Serve stops with an error,
// so argo-agent exits and its container restarts, if the store's caches don't
// fill within syncTimeout, as when argo-agent may not list the task sets.
func TestServeFailsIfCachesNeverFill(t *testing.T) {
	old := syncTimeout
	syncTimeout = 100 * time.Millisecond
	t.Cleanup(func() { syncTimeout = old })
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	client := argofake.NewClientset()
	client.PrependReactor("list", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierr.NewForbidden(wfv1.SchemeGroupVersion.WithResource("workflowtasksets").GroupResource(), "", nil)
	})
	s, _ := newTestServer(t, client)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, listener) }()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "failed to read the workflow's task set and task results")
	case <-time.After(10 * time.Second):
		t.Fatal("Serve kept serving with caches that never filled")
	}
}

type recorder struct {
	header http.Header
	status int
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(status int)      { r.status = status }

// TestHandOut checks that an actor gets only its own tasks, in node ID
// order, each until its result is written, and that each task's result is
// created as it is handed out.
func TestHandOut(t *testing.T) {
	ts := taskSet(map[string]string{
		"wf-10": "a-1",
		"wf-2":  "a-1",
		"wf-1":  "a-1",
		"wf-7":  "a-1",
		"wf-3":  "b-1",
	})
	h := newHarness(t, ts)
	want := []string{"wf-1", "wf-10", "wf-2", "wf-7"}
	// Ties are never broken in map order.
	for range 20 {
		require.Equal(t, want, h.server.offers(identity{atespace: testAtespace, name: "a-1"}))
	}
	var got []string
	for range 4 {
		task, resp := h.nextTask("a-1", time.Second)
		require.NotNil(t, task, resp.body)
		got = append(got, task.NodeID)
		assert.Equal(t, "tmpl-"+task.NodeID, task.Template.Name)
		assert.Equal(t, testNamespace, task.Namespace)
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
	assert.Equal(t, want, got, "in node ID order, and not b-1's task")

	task, resp := h.nextTask("a-1", 100*time.Millisecond)
	assert.Nil(t, task)
	assert.Equal(t, http.StatusNoContent, resp.status)
}

// TestWithdrawnTaskNotHandedOut checks that a task the controller has taken
// back is not handed out while argo-agent's cache still offers it, and that
// argo-agent looks for the task only once the task's result exists, as the
// controller looks for the result once it has removed the task.
func TestWithdrawnTaskNotHandedOut(t *testing.T) {
	withdrawn := func(completed string) *wfv1.WorkflowTaskSet {
		ts := taskSet(map[string]string{"wf-2": "b-1"})
		ts.Labels = map[string]string{common.LabelKeyCompleted: completed}
		return ts
	}
	for name, tc := range map[string]struct {
		live       *wfv1.WorkflowTaskSet
		err        error
		status     int
		wantClosed bool
	}{
		"running":    {live: withdrawn("false"), status: http.StatusNoContent, wantClosed: true},
		"completed":  {live: withdrawn("true"), status: http.StatusNoContent},
		"deleted":    {err: apierr.NewNotFound(schema.GroupResource{}, testWorkflow), status: http.StatusNoContent},
		"unreadable": {err: apierr.NewServiceUnavailable("down"), status: http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}))
			h.client.PrependReactor("get", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, tc.live, tc.err
			})
			h.client.ClearActions()
			task, resp := h.nextTask("a-1", 100*time.Millisecond)
			assert.Nil(t, task)
			assert.Equal(t, tc.status, resp.status, resp.body)
			result := h.result("wf-1")
			assert.Equal(t, tc.wantClosed, completed(result))
			if tc.wantClosed {
				assert.Empty(t, result.Phase, "the controller has its own reason for ending the step")
				assert.Equal(t, "the controller took the task back before its actor received it", result.Message)
			}
			actions := h.client.Actions()
			first := func(verb, resource string) int {
				return slices.IndexFunc(actions, func(a k8stesting.Action) bool { return a.Matches(verb, resource) })
			}
			assert.Less(t, first("create", "workflowtaskresults"), first("get", "workflowtasksets"))
		})
	}
}

// TestStaleOfferNotHandedOut checks that a task that has gone to another actor
// is not handed to the one argo-agent's cache still offers it to, and that its
// result keeps the record of the other actor and stays open for it.
func TestStaleOfferNotHandedOut(t *testing.T) {
	left := existingResult("wf-1", false)
	record, err := handOutRecord(wfv1.ActorTask{ActorName: "a-2"}, wfv1.Template{})
	require.NoError(t, err)
	left.Annotations = map[string]string{common.AnnotationKeyActorTask: record}
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}), left)
	h.client.PrependReactor("get", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, taskSet(map[string]string{"wf-1": "a-2"}), nil
	})
	task, resp := h.nextTask("a-1", 100*time.Millisecond)
	assert.Nil(t, task)
	assert.Equal(t, http.StatusNoContent, resp.status, resp.body)
	result := h.result("wf-1")
	assert.False(t, completed(result))
	assert.JSONEq(t, record, result.Annotations[common.AnnotationKeyActorTask])
}

// TestCompletedTaskNotHandedOut checks that a task whose result is complete is
// not handed out while argo-agent's cache lacks that result.
func TestCompletedTaskNotHandedOut(t *testing.T) {
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}), existingResult("wf-1", true))
	at, tmpl, ok := h.server.store.dispatched("wf-1")
	require.True(t, ok)
	task, err := h.server.handOut(h.ctx, "wf-1", at, tmpl)
	require.NoError(t, err)
	assert.Nil(t, task)
	assert.Equal(t, wfv1.NodeSucceeded, h.result("wf-1").Phase)
}

// TestDeletedTaskSetOffersNothing checks that a task set being deleted, as
// with its workflow, offers no task.
func TestDeletedTaskSetOffersNothing(t *testing.T) {
	ts := taskSet(map[string]string{"wf-1": "a-1"})
	ts.DeletionTimestamp = new(metav1.Now())
	ts.Finalizers = []string{"example.com/held"}
	h := newHarness(t, ts)
	task, resp := h.nextTask("a-1", 100*time.Millisecond)
	assert.Nil(t, task)
	assert.Equal(t, http.StatusNoContent, resp.status, resp.body)
}

// TestAtespaceChecked checks that an actor of another atespace than the
// workflow's namespace is refused, even under the name of the task's actor,
// and gets no task and can write no result.
func TestAtespaceChecked(t *testing.T) {
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}))
	resp := h.request(http.MethodGet, actor.TaskPath+"?"+actor.WaitParam+"=100ms", h.tokenIn("team-b", "a-1"), nil, nil)
	assert.Equal(t, http.StatusForbidden, resp.status, "a-1 of another atespace is refused")
	assert.Contains(t, resp.body, `names an actor in atespace "team-b", not the workflow's namespace "my-ns"`)

	resp = h.request(http.MethodPut, taskPath(actor.ResultPath, "wf-1"), h.tokenIn("team-b", "a-1"), actor.ResultRequest{Result: wfv1.NodeResult{Phase: wfv1.NodeSucceeded}}, nil)
	assert.Equal(t, http.StatusForbidden, resp.status)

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
	later := metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
	ts := taskSet(map[string]string{"none": "a-1", "deadline": "a-2"})
	ts.Spec.ActorDispatch["deadline"] = wfv1.ActorTask{
		ActorName:                 "a-2",
		Deadline:                  &later,
		IncludeScriptOutput:       true,
		TraceContext:              map[string]string{"traceparent": "00-abc-def-01"},
		ProgressPatchTickDuration: &metav1.Duration{Duration: time.Second},
		ProgressFileTickDuration:  &metav1.Duration{Duration: 2 * time.Second},
	}
	h := newHarness(t, ts, existingResult("none", false), existingResult("deadline", false))

	task, _ := h.nextTask("a-1", time.Second)
	require.NotNil(t, task)
	assert.Nil(t, task.Deadline, "no deadline")

	// The controller's absolute deadline is passed as is.
	task, _ = h.nextTask("a-2", time.Second)
	require.NotNil(t, task)
	assert.Equal(t, later.Time, task.Deadline.Time)
	assert.True(t, task.IncludeScriptOutput)
	assert.Equal(t, map[string]string{"traceparent": "00-abc-def-01"}, task.TraceContext)
	assert.Equal(t, time.Second, task.ProgressPatchTickDuration.Duration)
	assert.Equal(t, 2*time.Second, task.ProgressFileTickDuration.Duration)
}

// TestRestartRebuildsOffer starts argo-agent on a task set and results an
// earlier argo-agent left: an unfinished task is offered again, with its
// existing result, and a finished one isn't.
func TestRestartRebuildsOffer(t *testing.T) {
	h := newHarness(t,
		taskSet(map[string]string{"done": "a-1", "running": "a-1"}),
		existingResult("done", true),
		existingResult("running", false),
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

	refused := func(resp response, status int, reason string) {
		t.Helper()
		assert.Equal(t, status, resp.status, resp.body)
		assert.Equal(t, reason, strings.TrimSpace(resp.body))
	}
	refused(h.writeResult("b-1", "wf-1", succeeded), http.StatusConflict, "task wf-1 is not actor b-1's")
	refused(h.writeResult("a-1", "gone", succeeded), http.StatusConflict, "task gone is not on offer: its actor has been given task wf-1 since")
	refused(h.writeResult("a-1", "z-never", succeeded), http.StatusConflict, `task z-never has no result to write: workflowtaskresults.argoproj.io "z-never" not found`)
	refused(h.writeResult("a-1", "wf-1", wfv1.NodeResult{Phase: wfv1.NodeRunning}), http.StatusBadRequest, `a task's result must have a final phase, not "Running"`)

	resp := h.writeResult("a-1", "wf-1", succeeded)

	require.Equal(t, http.StatusNoContent, resp.status, resp.body)
	// A late result can't overwrite the first.
	refused(h.writeResult("a-1", "wf-1", wfv1.NodeResult{Phase: wfv1.NodeFailed}), http.StatusConflict, "task wf-1's node is already fulfilled")
	assert.Equal(t, wfv1.NodeSucceeded, h.result("wf-1").Phase)

	// A retried node: the controller removed the old attempt.
	h.updateTaskSet(func(ts *wfv1.WorkflowTaskSet) { delete(ts.Spec.ActorDispatch, "wf-2") })
	require.Eventually(t, func() bool {
		_, _, ok := h.server.store.dispatched("wf-2")
		return !ok
	}, 5*time.Second, 10*time.Millisecond)
	refused(h.writeResult("a-1", "wf-2", succeeded), http.StatusConflict, "task wf-2 is not on offer: its actor has been given task z-never since")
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
// task set, and 204 No Content if it doesn't within the wait.
func TestInterruptRelayed(t *testing.T) {
	h := newHarness(t, taskSet(map[string]string{"wf-1": "a-1"}))
	_, _ = h.nextTask("a-1", time.Second)
	control := func(actorName string, wait time.Duration) response {
		return h.request(http.MethodGet, taskPath(actor.ControlPath, "wf-1")+"?"+actor.WaitParam+"="+wait.String(), h.token(actorName), nil, nil)
	}

	resp := control("a-1", 100*time.Millisecond)
	require.Equal(t, http.StatusNoContent, resp.status, resp.body)

	resp = control("b-1", 100*time.Millisecond)
	assert.Equal(t, http.StatusNotFound, resp.status)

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
