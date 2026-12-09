//go:build !windows

package actor

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/emissary"
)

// fakeAgent is argo-agent's side of the protocol, as the tests need it.
type fakeAgent struct {
	*httptest.Server
	// offers are handed out by the task long poll, in order.
	offers chan Task
	// results receives every result written.
	results chan result
	// progress receives every progress reported.
	progress chan wfv1.Progress
	// failResults is how many result writes to answer 503 first.
	failResults    atomic.Int32
	resultAttempts atomic.Int32

	mu         sync.Mutex
	interrupts map[string]chan struct{}
	headers    []http.Header
}

type result struct {
	nodeID string
	result wfv1.NodeResult
}

func newFakeAgent(t *testing.T) *fakeAgent {
	a := &fakeAgent{
		offers:     make(chan Task, 10),
		results:    make(chan result, 10),
		progress:   make(chan wfv1.Progress, 100),
		interrupts: map[string]chan struct{}{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+TaskPath, func(w http.ResponseWriter, r *http.Request) {
		a.record(r)
		select {
		case task := <-a.offers:
			_ = json.NewEncoder(w).Encode(task)
		case <-time.After(a.wait(r)):
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("GET "+ControlPath, func(w http.ResponseWriter, r *http.Request) {
		a.record(r)
		select {
		case <-a.interrupt(r.PathValue("nodeID")):
			_ = json.NewEncoder(w).Encode(Control{Interrupted: true})
		case <-time.After(a.wait(r)):
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("PUT "+ResultPath, func(w http.ResponseWriter, r *http.Request) {
		a.record(r)
		a.resultAttempts.Add(1)
		if a.failResults.Add(-1) >= 0 {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		var req ResultRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.results <- result{nodeID: r.PathValue("nodeID"), result: req.Result}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT "+ProgressPath, func(w http.ResponseWriter, r *http.Request) {
		a.record(r)
		var req ProgressRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case a.progress <- req.Progress:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	})
	a.Server = httptest.NewServer(mux)
	t.Cleanup(a.Close)
	return a
}

func (a *fakeAgent) wait(r *http.Request) time.Duration {
	d, _ := time.ParseDuration(r.URL.Query().Get(WaitParam))
	return d
}

func (a *fakeAgent) record(r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.headers = append(a.headers, r.Header.Clone())
}

func (a *fakeAgent) interrupt(nodeID string) chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.interrupts[nodeID] == nil {
		a.interrupts[nodeID] = make(chan struct{})
	}
	return a.interrupts[nodeID]
}

// nextResult waits for the next result written.
func (a *fakeAgent) nextResult(t *testing.T) result {
	t.Helper()
	select {
	case r := <-a.results:
		return r
	case <-time.After(30 * time.Second):
		require.FailNow(t, "no result written")
		return result{}
	}
}

// startActor runs an actor's executor against agent until the test ends,
// and returns its readyz URL.
func startActor(t *testing.T, agent *fakeAgent, gracePeriod time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	process, err := executor.NewProcess(ctx, nil, nil, nil,
		func(paths executor.TaskPaths) executor.ContainerRuntimeExecutor {
			return emissary.New(paths.VarRunArgo)
		},
		executor.ProcessConfig{
			TerminationGracePeriod: gracePeriod,
			Actor:                  executor.ActorProcessConfig{Environ: []string{"PATH=/usr/bin:/bin"}},
		})
	require.NoError(t, err)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, process, Config{
			Client:        &Client{AgentURL: agent.URL},
			Listener:      listener,
			TasksDir:      t.TempDir(),
			PollWait:      200 * time.Millisecond,
			RetryInterval: 50 * time.Millisecond,
		})
	}()
	t.Cleanup(func() {
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
	return "http://" + listener.Addr().String() + ReadyzPath
}

// shellTask is a task running script with sh, with env.
func shellTask(nodeID, script string, env ...apiv1.EnvVar) Task {
	return Task{
		NodeID:       nodeID,
		WorkflowName: "wf",
		Template: wfv1.Template{
			Name:      "main",
			Container: &apiv1.Container{Command: []string{"/bin/sh", "-c", script}, Env: env},
		},
	}
}

func TestRun_RunsTaskAndWritesResult(t *testing.T) {
	agent := newFakeAgent(t)
	readyz := startActor(t, agent, time.Second)
	out := filepath.Join(t.TempDir(), "out")
	task := shellTask("wf-1", `printf hello > "$OUT"`, apiv1.EnvVar{Name: "OUT", Value: out})
	task.Template.Outputs.Parameters = []wfv1.Parameter{{Name: "msg", ValueFrom: &wfv1.ValueFrom{Path: out}}}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Equal(t, "wf-1", got.nodeID)
	assert.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	require.NotNil(t, got.result.Outputs)
	require.NotNil(t, got.result.Outputs.ExitCode)
	assert.Equal(t, "0", *got.result.Outputs.ExitCode)
	require.Len(t, got.result.Outputs.Parameters, 1)
	assert.Equal(t, "hello", got.result.Outputs.Parameters[0].Value.String())

	resp, err := http.Get(readyz) //nolint:noctx // a test
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestRun_SendsProtocolHeaders(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	agent.offers <- shellTask("wf-1", "true")
	agent.nextResult(t)

	agent.mu.Lock()
	defer agent.mu.Unlock()
	require.NotEmpty(t, agent.headers)
	for _, h := range agent.headers {
		assert.Equal(t, ProtocolVersion, h.Get(ProtocolHeader))
		assert.Equal(t, PlaceholderAuthorization, h.Get("Authorization"))
	}
}

func TestRun_FailedCommandFailsTask(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	agent.offers <- shellTask("wf-1", "exit 3")

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeFailed, got.result.Phase)
	assert.Equal(t, "main: Error (exit code 3)", got.result.Message)
}

func TestRun_StopsTaskAtDeadline(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	task := shellTask("wf-1", "sleep 30")
	task.Deadline = &metav1.Time{Time: time.Now().Add(time.Second)}
	start := time.Now()
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.Equal(t, wfv1.NodeFailed, got.result.Phase)
	assert.Equal(t, common.DeadlineExceededMessage, got.result.Message)
}

func TestRun_DoesNotStartTaskPastDeadline(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	marker := filepath.Join(t.TempDir(), "ran")
	task := shellTask("wf-1", `touch "$MARKER"`, apiv1.EnvVar{Name: "MARKER", Value: marker})
	// As after the actor was suspended past the task's deadline.
	task.Deadline = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeFailed, got.result.Phase)
	assert.Equal(t, common.DeadlineExceededMessage, got.result.Message)
	assert.NoFileExists(t, marker)
}

// An interrupted task gets SIGTERM first, and SIGKILL once its own grace
// period, not the executor's default, is over.
func TestRun_InterruptSendsSIGTERMThenSIGKILLAfterGrace(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Hour)
	dir := t.TempDir()
	started, termed := filepath.Join(dir, "started"), filepath.Join(dir, "termed")
	task := shellTask("wf-1", `trap 'echo term > "$TERMED"' TERM; touch "$STARTED"; while true; do sleep 0.1; done`,
		apiv1.EnvVar{Name: "STARTED", Value: started}, apiv1.EnvVar{Name: "TERMED", Value: termed})
	grace := 2 * time.Second
	task.GracePeriod = &metav1.Duration{Duration: grace}
	agent.offers <- task
	require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 10*time.Second, 50*time.Millisecond)

	interrupted := time.Now()
	close(agent.interrupt("wf-1"))
	got := agent.nextResult(t)
	elapsed := time.Since(interrupted)

	assert.Equal(t, wfv1.NodeFailed, got.result.Phase)
	assert.Equal(t, "the task was interrupted", got.result.Message)
	data, err := os.ReadFile(termed)
	require.NoError(t, err, "the task never got SIGTERM")
	assert.Equal(t, "term\n", string(data))
	assert.GreaterOrEqual(t, elapsed, grace, "SIGKILL came before the grace period was over")
	assert.Less(t, elapsed, grace+10*time.Second)
	require.NotNil(t, got.result.Outputs)
	assert.Equal(t, "137", *got.result.Outputs.ExitCode)
}

func TestRun_DoesNotRunRedeliveredTaskAgain(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	runs := filepath.Join(t.TempDir(), "runs")
	task := shellTask("wf-1", `echo run >> "$RUNS"`, apiv1.EnvVar{Name: "RUNS", Value: runs})
	agent.offers <- task
	assert.Equal(t, "wf-1", agent.nextResult(t).nodeID)

	// As argo-agent does after a restart, before it sees the result.
	agent.offers <- task
	agent.offers <- shellTask("wf-2", "true")
	assert.Equal(t, "wf-2", agent.nextResult(t).nodeID)

	data, err := os.ReadFile(runs)
	require.NoError(t, err)
	assert.Equal(t, "run\n", string(data))
	assert.Empty(t, agent.results)
}

// A task re-offered while its first run is in progress, as argo-agent does
// after a restart, is not run twice.
func TestRun_DoesNotRunTaskReofferedWhileRunning(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	runs := filepath.Join(t.TempDir(), "runs")
	task := shellTask("wf-1", `echo run >> "$RUNS"; sleep 1`, apiv1.EnvVar{Name: "RUNS", Value: runs})
	agent.offers <- task
	require.Eventually(t, func() bool { _, err := os.Stat(runs); return err == nil }, 10*time.Second, 10*time.Millisecond)
	agent.offers <- task
	assert.Equal(t, "wf-1", agent.nextResult(t).nodeID)
	agent.offers <- shellTask("wf-2", "true")
	assert.Equal(t, "wf-2", agent.nextResult(t).nodeID)

	data, err := os.ReadFile(runs)
	require.NoError(t, err)
	assert.Equal(t, "run\n", string(data))
	assert.Empty(t, agent.results)
}

func TestRun_RetriesResultWrite(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	agent.failResults.Store(2)
	agent.offers <- shellTask("wf-1", "true")

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeSucceeded, got.result.Phase)
	assert.Equal(t, int32(3), agent.resultAttempts.Load())
}

func TestRun_RefusesExistingOutputPath(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	dir := t.TempDir()
	out, marker := filepath.Join(dir, "out"), filepath.Join(dir, "ran")
	// What an earlier step in the actor left.
	require.NoError(t, os.WriteFile(out, []byte("earlier"), 0o600))
	task := shellTask("wf-1", `touch "$MARKER"`, apiv1.EnvVar{Name: "MARKER", Value: marker})
	task.Template.Outputs.Parameters = []wfv1.Parameter{{Name: "msg", ValueFrom: &wfv1.ValueFrom{Path: out}}}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeError, got.result.Phase)
	assert.Contains(t, got.result.Message, "check-output-paths")
	assert.Contains(t, got.result.Message, out)
	assert.NoFileExists(t, marker)
}

func TestRun_RefusesArtifacts(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	task := shellTask("wf-1", "true")
	task.Template.Outputs.Artifacts = []wfv1.Artifact{{Name: "data", Path: filepath.Join(t.TempDir(), "data")}}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeError, got.result.Phase)
	assert.Contains(t, got.result.Message, `output artifact "data": artifacts in actor steps are not implemented yet`)
}

func TestRun_ReportsProgress(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	task := shellTask("wf-1", `echo 1/2 > "$ARGO_PROGRESS_FILE"; sleep 2`)
	task.ProgressPatchTickDuration = &metav1.Duration{Duration: 100 * time.Millisecond}
	task.ProgressFileTickDuration = &metav1.Duration{Duration: 100 * time.Millisecond}
	agent.offers <- task

	select {
	case p := <-agent.progress:
		assert.Equal(t, wfv1.Progress("1/2"), p)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no progress reported")
	}
	assert.Equal(t, wfv1.NodeSucceeded, agent.nextResult(t).result.Phase)
}

func TestClient_FillsAgentKeyFromNameFile(t *testing.T) {
	nameFile := filepath.Join(t.TempDir(), "name")
	require.NoError(t, os.WriteFile(nameFile, []byte("abc123-repo\n"), 0o600))
	c := &Client{AgentURL: "http://" + AgentKeyPlaceholder + "-agent.ns.svc:9090", NameFile: nameFile}
	base, err := c.baseURL()
	require.NoError(t, err)
	assert.Equal(t, "http://abc123-agent.ns.svc:9090", base)

	// A forked actor's name is read again.
	require.NoError(t, os.WriteFile(nameFile, []byte("def456-fork"), 0o600))
	base, err = c.baseURL()
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(base, "http://def456-agent."))

	require.NoError(t, os.WriteFile(nameFile, []byte("nohyphen"), 0o600))
	_, err = c.baseURL()
	assert.ErrorContains(t, err, "has no agent key")
}

func TestRun_ReportsScriptResult(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	agent.offers <- Task{
		NodeID:              "wf-1",
		IncludeScriptOutput: true,
		Template: wfv1.Template{
			Name:   "main",
			Script: &wfv1.ScriptTemplate{Container: apiv1.Container{Command: []string{"/bin/sh"}}, Source: "echo 42"},
		},
	}

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	require.NotNil(t, got.result.Outputs)
	require.NotNil(t, got.result.Outputs.Result)
	assert.Equal(t, "42", *got.result.Outputs.Result)
}
