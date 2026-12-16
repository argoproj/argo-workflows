package controller

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argofake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/actor"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/actoragent"
)

// outputTemplates run one step that has an output parameter and artifact, and
// archives its log.
const outputTemplates = `
  - name: main
    steps:
    - - name: build
        template: build
  - name: build
    archiveLocation: {archiveLogs: true}
    actor:
      key: s
      image: ` + actorImage + `
      command: [make]
    outputs:
      parameters:
      - name: p
        globalName: g
        valueFrom: {path: /tmp/p}
      artifacts:
      - name: out
        path: /tmp/out
`

var outputSteps = actorWorkflow(outputTemplates)

// lateOutputs are the outputs of the step of outputSteps as a task result
// has them.
func lateOutputs() *wfv1.Outputs {
	return &wfv1.Outputs{
		ExitCode:   new("143"),
		Parameters: []wfv1.Parameter{{Name: "p", GlobalName: "g", Value: wfv1.AnyStringPtr("late")}},
		Artifacts: wfv1.Artifacts{
			{Name: "out", Path: "/tmp/out", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "build/out.tgz"}}},
			{Name: "main-logs", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "build/main.log"}}},
		},
	}
}

// interrupts are the ways a running actor step is interrupted, with the
// message its node gets.
var interrupts = map[string]struct {
	message string
	apply   func(wf *wfv1.Workflow)
}{
	"stop":      {"Stopped with strategy 'Stop'", func(wf *wfv1.Workflow) { wf.Spec.Shutdown = wfv1.ShutdownStrategyStop }},
	"terminate": {"Stopped with strategy 'Terminate'", func(wf *wfv1.Workflow) { wf.Spec.Shutdown = wfv1.ShutdownStrategyTerminate }},
	// A Stop or Terminate WorkflowAction the controller accepted.
	"stop action":      {"Stopped with strategy 'Stop'", func(wf *wfv1.Workflow) { wf.Status.Shutdown = wfv1.ShutdownStrategyStop }},
	"terminate action": {"Stopped with strategy 'Terminate'", func(wf *wfv1.Workflow) { wf.Status.Shutdown = wfv1.ShutdownStrategyTerminate }},
	"deadline": {common.DeadlineExceededMessage, func(wf *wfv1.Workflow) {
		wf.Spec.ActiveDeadlineSeconds = new(int64(1))
		wf.Status.StartedAt = metav1.NewTime(time.Now().Add(-time.Hour))
	}},
}

// A running step that is interrupted fails at once, but the workflow waits
// for its final result, and keeps its outputs and archived log, as a pod's.
func TestActorInterruptKeepsLateOutputs(t *testing.T) {
	for name, interrupt := range interrupts {
		t.Run(name, func(t *testing.T) {
			h := newArtifactRepoHarness(t, outputSteps, testS3Repository)
			build := h.dispatch("build")
			require.NotNil(t, build.ActorTask, build.Message)
			h.handOut(build.ID)
			h.reconcile()
			h.updateStored(interrupt.apply)
			for range 3 {
				h.reconcile()
			}
			build = h.node("build")
			assert.Equal(t, wfv1.NodeFailed, build.Phase, "failed at once")
			assert.False(t, h.offered(build.ID), "interrupted")
			require.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase, "waits for the final result")
			failedAt := build.FinishedAt

			h.writeResult(build.ID, true, wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Message: "ignored", Outputs: lateOutputs(), Progress: "1/1"})
			h.reconcile()
			build = h.node("build")
			assert.Equal(t, wfv1.NodeFailed, build.Phase, "it keeps its phase")
			assert.Equal(t, interrupt.message, build.Message)
			assert.Equal(t, failedAt, build.FinishedAt)
			assert.Equal(t, lateOutputs(), build.Outputs)
			stored := h.stored()
			assert.Equal(t, wfv1.WorkflowFailed, stored.Status.Phase)
			require.NotNil(t, stored.Status.Outputs, "a global output is exported")
			assert.Equal(t, "late", stored.Status.Outputs.Parameters[0].Value.String())

			h.reconcile()
			h.reconcile()
			assert.Empty(t, h.rt.Actors("default"), "the cleanup does not wait out the grace period")
			assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
		})
	}
}

// A WorkflowAction, as argo stop and argo terminate create, interrupts a
// running step in the operation that applies it, and the action succeeds.
func TestActorInterruptedByWorkflowAction(t *testing.T) {
	for action, message := range map[wfv1.WorkflowActionType]string{
		wfv1.ActionTypeStop:      "Stopped with strategy 'Stop'",
		wfv1.ActionTypeTerminate: "Stopped with strategy 'Terminate'",
	} {
		t.Run(string(action), func(t *testing.T) {
			h := newActorHarness(t, outputSteps)
			build := h.dispatch("build")
			h.handOut(build.ID)
			h.reconcile()
			a := newTestAction("interrupt", h.wf.Name, action, func(a *wfv1.WorkflowAction) { a.Namespace = h.wf.Namespace })
			actions := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowActions(a.Namespace)
			_, err := actions.Create(h.ctx(), a, metav1.CreateOptions{})
			require.NoError(t, err)
			// The informer may not have seen it yet.
			require.NoError(t, h.controller.wfActionInformer.GetIndexer().Add(a))

			h.reconcileOnce()
			assert.Equal(t, message, h.node("build").Message)
			assert.False(t, h.offered(build.ID), "interrupted")
			assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase, "waits for the final result")
			applied, err := actions.Get(h.ctx(), a.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, wfv1.WorkflowActionSucceeded, applied.Status.Phase)

			h.writeResult(build.ID, true, wfv1.NodeResult{Phase: wfv1.NodeFailed, Outputs: lateOutputs()})
			h.reconcile()
			assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
			assert.Equal(t, lateOutputs(), h.node("build").Outputs)
		})
	}
}

// The wait for an interrupted step's final result ends when the grace period
// plus backstopSlack has passed since it was interrupted, whether or not the
// controller restarted meanwhile: each operation here knows only the stored
// workflow.
func TestActorInterruptWaitIsBounded(t *testing.T) {
	for name, interrupt := range interrupts {
		t.Run(name, func(t *testing.T) {
			queue := &delayQueue{}
			h := newActorHarness(t, outputSteps, queue)
			build := h.dispatch("build")
			h.handOut(build.ID)
			h.reconcile()
			h.updateStored(interrupt.apply)
			h.reconcile()
			settings := h.controller.actorRuntime.settings
			h.setRuntime(h.rt, settings)
			bound := settings.gracePeriod + settings.backstopSlack
			elapsed := func(d time.Duration) {
				h.updateStored(func(wf *wfv1.Workflow) {
					n := wf.Status.Nodes[build.ID]
					n.FinishedAt = metav1.NewTime(time.Now().Add(-d))
					wf.Status.Nodes[build.ID] = n
				})
			}
			elapsed(bound - 10*time.Second)
			queue.take()
			h.reconcile()
			assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase)
			due := false
			for _, delay := range queue.take() {
				due = due || delay > 5*time.Second && delay <= 10*time.Second
			}
			assert.True(t, due, "looked at again when the wait ends")

			elapsed(bound + time.Second)
			h.reconcile()
			stored := h.stored()
			assert.Equal(t, wfv1.WorkflowFailed, stored.Status.Phase)
			assert.Equal(t, interrupt.message, h.node("build").Message)
			for range 2 {
				h.reconcile()
			}
			assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
		})
	}
}

// A step whose task argo-agent has not handed out has no result to wait for.
func TestActorInterruptNotHandedOutDoesNotWait(t *testing.T) {
	for name, interrupt := range interrupts {
		for _, started := range []bool{false, true} {
			t.Run(name+map[bool]string{true: " offered", false: " actor not started"}[started], func(t *testing.T) {
				h := newActorHarness(t, outputSteps)
				if started {
					require.NotNil(t, h.dispatch("build").ActorTask)
				} else {
					h.reconcile()
					require.Nil(t, h.node("build").ActorTask)
				}
				h.updateStored(interrupt.apply)
				h.reconcileOnce()
				assert.Equal(t, wfv1.NodeFailed, h.node("build").Phase)
				assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
			})
		}
	}
}

// Nothing reports for an interrupted step whose actor has crashed, so the
// workflow waits no more.
func TestActorInterruptCrashEndsWait(t *testing.T) {
	h := newActorHarness(t, outputSteps)
	build := h.dispatch("build")
	h.handOut(build.ID)
	h.reconcile()
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcile()
	require.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase)
	require.NoError(t, h.rt.Crash(h.ref(build.ActorTask.ActorName), "out of memory"))
	for range 2 {
		h.reconcile()
	}
	assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	assert.Equal(t, "Stopped with strategy 'Stop'", h.node("build").Message)
}

// After a stop the exit handler runs while the stopped step's result is
// awaited, as with pods, and the workflow completes only once both are in.
func TestActorInterruptWithExitHandler(t *testing.T) {
	h := newActorHarness(t, actorWorkflow(outputTemplates+`
  - name: exit
    actor:
      image: `+actorImage+`
      command: [true]
`))
	h.updateStored(func(wf *wfv1.Workflow) { wf.Spec.OnExit = "exit" })
	build := h.dispatch("build")
	h.handOut(build.ID)
	h.reconcile()
	h.shutdown(wfv1.ShutdownStrategyStop)
	exit := h.runStep("actors.onExit")
	assert.Equal(t, wfv1.NodeSucceeded, exit.Phase, exit.Message)
	assert.Equal(t, wfv1.WorkflowRunning, h.stored().Status.Phase, "the stopped step has not reported")
	h.writeResult(build.ID, true, wfv1.NodeResult{Phase: wfv1.NodeFailed, Outputs: lateOutputs()})
	h.reconcile()
	assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	assert.Equal(t, lateOutputs(), h.node("build").Outputs)
}

// The artifacts and the log an interrupted step saved late are recorded
// before the workflow completes, so artifact GC deletes them.
func TestArtifactGCCollectsLateActorOutputs(t *testing.T) {
	h := newArtifactRepoHarness(t, strings.Replace(outputSteps, "spec:\n", "spec:\n  artifactGC: {strategy: OnWorkflowCompletion}\n", 1), testS3Repository)
	build := h.dispatch("build")
	h.handOut(build.ID)
	h.reconcile()
	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcile()
	h.writeResult(build.ID, true, wfv1.NodeResult{Phase: wfv1.NodeFailed, Outputs: lateOutputs()})
	for range 3 {
		h.reconcile()
	}
	tasks, err := h.controller.wfclientset.ArgoprojV1alpha1().WorkflowArtifactGCTasks("default").List(h.ctx(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, tasks.Items, 1)
	collected := tasks.Items[0].Spec.ArtifactsByNode[build.ID].Artifacts
	assert.Contains(t, collected, "out")
	assert.Contains(t, collected, "main-logs")
}

// actorTokens is an issuer of actor tokens, as Agent Substrate's.
type actorTokens struct {
	*httptest.Server
	key *ecdsa.PrivateKey
}

func newActorTokens(t *testing.T) *actorTokens {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	iss := &actorTokens{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": iss.URL, "jwks_uri": iss.URL + "/keys", "id_token_signing_alg_values_supported": []string{"ES256"}})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "test", Algorithm: string(jose.ES256), Use: "sig"}}})
	})
	iss.Server = httptest.NewTLSServer(mux)
	t.Cleanup(iss.Close)
	return iss
}

// trustBundle is the path of a PEM file with the issuer's certificate.
func (iss *actorTokens) trustBundle(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trust-bundle.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: iss.Certificate().Raw}), 0o600))
	return path
}

// token names the actor of the atespace argo-default, for audience.
func (iss *actorTokens) token(t *testing.T, audience, actorName string) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: iss.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test"))
	require.NoError(t, err)
	raw, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: iss.URL, Subject: "actor/argo-default/" + actorName, Audience: jwt.Audience{audience},
		Expiry: jwt.NewNumericDate(time.Now().Add(5 * time.Minute)), IssuedAt: jwt.NewNumericDate(time.Now()),
	}).Serialize()
	require.NoError(t, err)
	return raw
}

// startActorAgent serves the workflow's actor steps with a real argo-agent
// on the harness's API, and returns a function that sends it a request as
// the actor actorName's executor does, through the egress gateway.
func (h *actorHarness) startActorAgent() func(method, path, actorName string, body any) (int, []byte) {
	h.t.Helper()
	tokens := newActorTokens(h.t)
	server, err := actoragent.New(actoragent.Config{
		Namespace:    h.wf.Namespace,
		WorkflowName: h.wf.Name,
		WorkflowUID:  h.wf.UID,
		IssuerURL:    tokens.URL,
		TrustBundle:  tokens.trustBundle(h.t),
		Audience:     "test",
		Client:       h.controller.wfclientset,
		KubeClient:   h.controller.kubeclientset,
	})
	require.NoError(h.t, err)
	listener, err := (&net.ListenConfig{}).Listen(h.t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(h.t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(h.t, server.Serve(h.ctx(), listener))
	}()
	// The test's context ends before its cleanups run.
	h.t.Cleanup(func() { <-done })
	return func(method, path, actorName string, body any) (int, []byte) {
		h.t.Helper()
		data, err := json.Marshal(body)
		require.NoError(h.t, err)
		req, err := http.NewRequestWithContext(h.t.Context(), method, "http://"+listener.Addr().String()+path, bytes.NewReader(data))
		require.NoError(h.t, err)
		req.Header.Set(actor.ProtocolHeader, actor.ProtocolVersion)
		req.Header.Set("Authorization", "Bearer "+tokens.token(h.t, "test", actorName))
		resp, err := http.DefaultClient.Do(req)
		require.NoError(h.t, err)
		defer func() { _ = resp.Body.Close() }()
		answer := new(bytes.Buffer)
		_, err = answer.ReadFrom(resp.Body)
		require.NoError(h.t, err)
		return resp.StatusCode, answer.Bytes()
	}
}

// With a real argo-agent: a stopped step's executor learns that it is
// interrupted, its final report is accepted after its task has left the
// task set, and its outputs and archived log are on the node of the
// completed workflow, whose cleanup doesn't wait out the grace period.
func TestActorStopReportsThroughAgent(t *testing.T) {
	repo := testS3Repository.DeepCopy()
	repo.S3.AccessKeySecret = &apiv1.SecretKeySelector{LocalObjectReference: apiv1.LocalObjectReference{Name: "s3"}, Key: "access"}
	repo.S3.SecretKeySecret = &apiv1.SecretKeySelector{LocalObjectReference: apiv1.LocalObjectReference{Name: "s3"}, Key: "secret"}
	repo.S3.Region = "us-east-1"
	h := newArtifactRepoHarness(t, outputSteps, repo)
	_, err := h.controller.kubeclientset.CoreV1().Secrets("default").Create(h.ctx(), &apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3"},
		Data:       map[string][]byte{"access": []byte("test"), "secret": []byte("test")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	// As the API server, give each created result a UID.
	h.controller.wfclientset.(*argofake.Clientset).PrependReactor("create", "workflowtaskresults", func(action k8stesting.Action) (bool, runtime.Object, error) {
		result := action.(k8stesting.CreateAction).GetObject().(*wfv1.WorkflowTaskResult)
		result.UID = types.UID("uid-" + result.Name)
		return false, nil, nil
	})
	cached := func(nodeID string, ok func(r *wfv1.WorkflowTaskResult) bool) {
		t.Helper()
		require.Eventually(t, func() bool {
			obj, exists, err := h.controller.taskResultInformer.GetStore().GetByKey("default/" + nodeID)
			return err == nil && exists && ok(obj.(*wfv1.WorkflowTaskResult))
		}, 10*time.Second, time.Millisecond)
	}
	build := h.dispatch("build")
	require.NotNil(t, build.ActorTask, build.Message)
	name := build.ActorTask.ActorName

	request := h.startActorAgent()
	status, body := request(http.MethodGet, actor.TaskPath+"?"+actor.WaitParam+"=10s", name, nil)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var task actor.Task
	require.NoError(t, json.Unmarshal(body, &task))
	require.Equal(t, build.ID, task.NodeID)
	cached(build.ID, func(*wfv1.WorkflowTaskResult) bool { return true })
	h.reconcile()
	require.Equal(t, wfv1.NodeRunning, h.node("build").Phase)

	h.shutdown(wfv1.ShutdownStrategyStop)
	h.reconcile()
	path := func(pattern string) string {
		return strings.ReplaceAll(pattern, actor.NodeIDPlaceholder, build.ID)
	}
	require.Eventually(t, func() bool {
		code, _ := request(http.MethodGet, path(actor.ControlPath)+"?"+actor.WaitParam+"=1s", name, nil)
		return code == http.StatusGone
	}, 10*time.Second, time.Millisecond, "interrupted")

	outputs := lateOutputs()
	outputs.Artifacts = wfv1.Artifacts{task.Template.Outputs.Artifacts[0], {Name: "main-logs"}}
	status, body = request(http.MethodPut, path(actor.ResultPath), name, actor.ResultRequest{Result: wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: "the task was interrupted", Outputs: outputs}})
	require.Equal(t, http.StatusNoContent, status, "%s", body)
	cached(build.ID, outputsFinalized)

	h.reconcile()
	assert.Equal(t, wfv1.WorkflowFailed, h.stored().Status.Phase)
	build = h.node("build")
	assert.Equal(t, "Stopped with strategy 'Stop'", build.Message)
	require.NotNil(t, build.Outputs)
	require.Len(t, build.Outputs.Parameters, 1)
	assert.Equal(t, "late", build.Outputs.Parameters[0].Value.String())
	require.Len(t, build.Outputs.Artifacts, 2)
	assert.Regexp(t, `^actors/.+/out.tgz$`, build.Outputs.Artifacts[0].S3.Key)
	assert.Equal(t, "main-logs", build.Outputs.Artifacts[1].Name)
	assert.Regexp(t, `^actors/.+/main.log$`, build.Outputs.Artifacts[1].S3.Key)
	for range 2 {
		h.reconcile()
	}
	assert.Empty(t, h.rt.Actors("default"), "cleaned up at once")
	assert.NotContains(t, h.stored().Finalizers, common.FinalizerActors)
}
