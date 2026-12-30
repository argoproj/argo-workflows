//go:build !windows

package actor

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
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
	// failResults is how many result writes to answer 503 first, or
	// failStatus if set.
	failResults atomic.Int32
	failStatus  atomic.Int32
	// refuseResults is how many result writes to answer 409 first, which
	// the executor doesn't retry.
	refuseResults  atomic.Int32
	resultAttempts atomic.Int32

	mu         sync.Mutex
	interrupts map[string]chan struct{}
	headers    []http.Header
	// requests are the method and path of every request but a control poll.
	requests []string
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
			http.Error(w, "the task is no longer on offer", http.StatusGone)
		case <-time.After(a.wait(r)):
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("PUT "+ResultPath, func(w http.ResponseWriter, r *http.Request) {
		a.record(r)
		a.resultAttempts.Add(1)
		if a.failResults.Add(-1) >= 0 {
			http.Error(w, "restarting", cmp.Or(int(a.failStatus.Load()), http.StatusServiceUnavailable))
			return
		}
		if a.refuseResults.Add(-1) >= 0 {
			http.Error(w, "refused", http.StatusConflict)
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
	if r.Pattern != "GET "+ControlPath {
		a.requests = append(a.requests, r.Method+" "+r.URL.Path)
	}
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

// writeNameFile writes a file holding an actor's name, and returns its path.
func writeNameFile(t *testing.T) string {
	t.Helper()
	nameFile := filepath.Join(t.TempDir(), "name")
	require.NoError(t, os.WriteFile(nameFile, []byte("abc123-repo\n"), 0o600))
	return nameFile
}

// startActor runs an actor's executor against agent until the test ends,
// and returns its readyz URL.
func startActor(t *testing.T, agent *fakeAgent, gracePeriod time.Duration) string {
	t.Helper()
	return startActorIn(t, agent, gracePeriod, t.TempDir())
}

// startActorIn is startActor with the tasks' directories beneath tasksDir,
// and protected the executor's own files.
func startActorIn(t *testing.T, agent *fakeAgent, gracePeriod time.Duration, tasksDir string, protected ...string) string {
	t.Helper()
	return startActorLogging(logging.TestContext(t.Context()), t, agent, gracePeriod, tasksDir, protected...)
}

// startActorLogging is startActorIn with the logger of ctx.
func startActorLogging(ctx context.Context, t *testing.T, agent *fakeAgent, gracePeriod time.Duration, tasksDir string, protected ...string) string {
	t.Helper()
	setForTest(t, &pollWait, 200*time.Millisecond)
	setForTest(t, &retryInterval, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(ctx)
	process, err := executor.NewProcess(ctx, nil, nil, nil,
		func(paths executor.TaskPaths) executor.ContainerRuntimeExecutor {
			return emissary.New(paths.VarRunArgo)
		},
		executor.ProcessConfig{
			TerminationGracePeriod: gracePeriod,
			Actor:                  executor.ActorProcessConfig{Environ: []string{"PATH=" + os.Getenv("PATH")}, OwnFiles: protected}, //nolint:forbidigo // the test commands need the PATH of the test process
		})
	require.NoError(t, err)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	nameFile := writeNameFile(t)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, process, Config{
			Client:   &Client{AgentURL: agent.URL, NameFile: nameFile},
			Listener: listener,
			TasksDir: tasksDir,
		})
	}()
	t.Cleanup(func() {
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
	return "http://" + listener.Addr().String() + actors.ReadyzPath
}

// shellTask is a task running script with sh, with env.
func shellTask(nodeID, script string, env ...apiv1.EnvVar) Task {
	return Task{
		NodeID:       nodeID,
		Namespace:    "my-ns",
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

// TestRun_WorkingDir checks that a command runs in its template's
// workingDir, or else in the executor's own.
func TestRun_WorkingDir(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	own, err := os.Getwd()
	require.NoError(t, err)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for nodeID, tc := range map[string]struct{ workingDir, want string }{
		"wf-set":   {workingDir: dir, want: dir},
		"wf-unset": {want: own},
	} {
		out := filepath.Join(t.TempDir(), "out")
		task := shellTask(nodeID, `pwd > "$OUT"`, apiv1.EnvVar{Name: "OUT", Value: out})
		task.Template.Container.WorkingDir = tc.workingDir
		agent.offers <- task

		got := agent.nextResult(t)
		require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
		data, err := os.ReadFile(out)
		require.NoError(t, err)
		assert.Equal(t, tc.want, strings.TrimSpace(string(data)), nodeID)
	}
}

func TestRun_StopsTaskAtDeadline(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	started := filepath.Join(t.TempDir(), "started")
	task := shellTask("wf-1", `touch "$STARTED"; sleep 30`, apiv1.EnvVar{Name: "STARTED", Value: started})
	// Sent in whole seconds, so up to a second sooner.
	task.Deadline = &metav1.Time{Time: time.Now().Add(2 * time.Second)}
	start := time.Now()
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.Equal(t, wfv1.NodeFailed, got.result.Phase)
	assert.Equal(t, common.DeadlineExceededMessage, got.result.Message)
	assert.FileExists(t, started, "the deadline passed before the command ran")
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

// An interrupted task gets SIGTERM first, and SIGKILL once the grace period
// is over.
func TestRun_InterruptSendsSIGTERMThenSIGKILLAfterGrace(t *testing.T) {
	agent := newFakeAgent(t)
	grace := 2 * time.Second
	startActor(t, agent, grace)
	dir := t.TempDir()
	started, termed := filepath.Join(dir, "started"), filepath.Join(dir, "termed")
	task := shellTask("wf-1", `trap 'echo term > "$TERMED"' TERM; touch "$STARTED"; while true; do sleep 0.1; done`,
		apiv1.EnvVar{Name: "STARTED", Value: started}, apiv1.EnvVar{Name: "TERMED", Value: termed})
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

// Stopping a task signals the command's whole process group, so a process
// the command started in the background is stopped with it.
func TestRun_InterruptSignalsProcessGroup(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, 10*time.Second)
	dir := t.TempDir()
	pidFile, termed := filepath.Join(dir, "pid"), filepath.Join(dir, "termed")
	// The background process records its pid once its trap is set, and
	// leaves the command's output alone, so the command's end doesn't wait
	// for it.
	task := shellTask("wf-1", `(trap 'echo term > "$TERMED"; exit' TERM; sh -c 'echo $PPID' > "$PID.tmp"; mv "$PID.tmp" "$PID"; while true; do sleep 0.1; done) > /dev/null 2>&1 &
wait`,
		apiv1.EnvVar{Name: "PID", Value: pidFile}, apiv1.EnvVar{Name: "TERMED", Value: termed})
	agent.offers <- task
	require.Eventually(t, func() bool { _, err := os.Stat(pidFile); return err == nil }, 10*time.Second, 50*time.Millisecond)
	data, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	close(agent.interrupt("wf-1"))
	got := agent.nextResult(t)

	assert.Equal(t, wfv1.NodeFailed, got.result.Phase)
	assert.Equal(t, "the task was interrupted", got.result.Message)
	assert.Eventually(t, func() bool { _, err := os.Stat(termed); return err == nil }, 5*time.Second, 50*time.Millisecond,
		"the command's background process never got SIGTERM")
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

func TestRun_RetriesResultWrite(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	agent.failResults.Store(2)
	agent.offers <- shellTask("wf-1", "true")

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeSucceeded, got.result.Phase)
	assert.Equal(t, int32(3), agent.resultAttempts.Load())
}

// A task offered again after its result couldn't be written has the same
// result written, and is not run again.
func TestRun_WritesLostResultWhenReoffered(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	agent.refuseResults.Store(1)
	dir := t.TempDir()
	runs, out := filepath.Join(dir, "runs"), filepath.Join(dir, "out")
	task := shellTask("wf-1", `echo run >> "$RUNS"; printf hello > "$OUT"`,
		apiv1.EnvVar{Name: "RUNS", Value: runs}, apiv1.EnvVar{Name: "OUT", Value: out})
	task.Template.Outputs.Parameters = []wfv1.Parameter{{Name: "msg", ValueFrom: &wfv1.ValueFrom{Path: out}}}
	agent.offers <- task
	require.Eventually(t, func() bool { return agent.resultAttempts.Load() == 1 }, 10*time.Second, 10*time.Millisecond)

	agent.offers <- task
	got := agent.nextResult(t)
	assert.Equal(t, "wf-1", got.nodeID)
	assert.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	require.NotNil(t, got.result.Outputs)
	require.Len(t, got.result.Outputs.Parameters, 1)
	assert.Equal(t, "hello", got.result.Outputs.Parameters[0].Value.String())

	// Once written, it is not written again.
	agent.offers <- task
	agent.offers <- shellTask("wf-2", "true")
	assert.Equal(t, "wf-2", agent.nextResult(t).nodeID)
	assert.Equal(t, int32(3), agent.resultAttempts.Load())
	data, err := os.ReadFile(runs)
	require.NoError(t, err)
	assert.Equal(t, "run\n", string(data))
}

// setForTest sets *v to value until the test ends. Tests that set package
// variables don't run in parallel.
func setForTest[T any](t *testing.T, v *T, value T) {
	t.Helper()
	old := *v
	*v = value
	t.Cleanup(func() { *v = old })
}

// sourceWithLostResult is a source whose task wf-1 is over, but whose result
// fail made argo-agent not take, with wf-2 on offer. rewriteWait is set for
// the test.
func sourceWithLostResult(ctx context.Context, t *testing.T, wait time.Duration, fail func(*fakeAgent)) (*fakeAgent, *Source) {
	t.Helper()
	setForTest(t, &rewriteWait, wait)
	setForTest(t, &pollWait, 50*time.Millisecond)
	setForTest(t, &retryInterval, 10*time.Millisecond)
	agent := newFakeAgent(t)
	source := &Source{Client: &Client{AgentURL: agent.URL, NameFile: writeNameFile(t)}, TasksDir: t.TempDir()}
	t.Cleanup(source.endCurrent)
	agent.offers <- shellTask("wf-1", "true")
	_, ok, err := source.Next(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	fail(agent)
	require.Error(t, source.current.WriteResult(ctx, wfv1.NodeResult{Phase: wfv1.NodeSucceeded}))
	agent.offers <- shellTask("wf-2", "true")
	return agent, source
}

// An actor resumed after its long poll broke asks for its next task again
// almost at once, but backs off while argo-agent stays away.
func TestSource_PollsAgainSoonAfterBrokenPoll(t *testing.T) {
	setForTest(t, &retryInterval, 200*time.Millisecond)
	setForTest(t, &firstRetryInterval, 10*time.Millisecond)
	for name, tc := range map[string]struct {
		broken   int32
		min, max time.Duration
	}{
		"one":     {1, 10 * time.Millisecond, 200 * time.Millisecond},
		"several": {7, 710 * time.Millisecond, 5 * time.Second}, // 10+20+40+80+160+200+200
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(logging.TestContext(t.Context()), 10*time.Second)
			defer cancel()
			agent := newFakeAgent(t)
			var polls atomic.Int32
			flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if polls.Add(1) <= tc.broken {
					panic(http.ErrAbortHandler)
				}
				agent.Config.Handler.ServeHTTP(w, r)
			}))
			defer flaky.Close()
			source := &Source{Client: &Client{AgentURL: flaky.URL, NameFile: writeNameFile(t)}, TasksDir: t.TempDir()}
			t.Cleanup(source.endCurrent)
			agent.offers <- shellTask("wf-1", "true")

			start := time.Now()
			_, ok, err := source.Next(ctx)
			took := time.Since(start)
			require.NoError(t, err)
			require.True(t, ok)
			assert.GreaterOrEqual(t, took, tc.min)
			assert.Less(t, took, tc.max)
		})
	}
}

// What the executor does with a result it gave up writing before it asks for
// another task, though the result's own task isn't offered again: argo-agent
// takes a task the controller has withdrawn as never received once the actor
// asks for one.
func TestSource_LostResultBeforeNextTask(t *testing.T) {
	const (
		ask   = "GET /actor/v1/task"
		write = "PUT /actor/v1/tasks/wf-1/result"
	)
	for name, tc := range map[string]struct {
		rewriteWait time.Duration
		fail        func(*fakeAgent)
		requests    []string
		written     bool
	}{
		"written before it asks, however often that fails": {
			rewriteWait: time.Minute,
			fail:        func(a *fakeAgent) { a.failResults.Store(3) },
			requests:    []string{ask, write, write, write, write, ask},
			written:     true,
		},
		"refused, so not sent again": {
			rewriteWait: time.Minute,
			fail:        func(a *fakeAgent) { a.refuseResults.Store(1) },
			requests:    []string{ask, write, ask},
		},
		"answered for good, so sent once more": {
			rewriteWait: time.Minute,
			fail:        func(a *fakeAgent) { a.failStatus.Store(http.StatusBadRequest); a.failResults.Store(10) },
			requests:    []string{ask, write, write, ask},
		},
		"still failing after rewriteWait": {
			rewriteWait: time.Nanosecond,
			fail:        func(a *fakeAgent) { a.failResults.Store(10) },
			requests:    []string{ask, write, write, ask},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(logging.TestContext(t.Context()), 10*time.Second)
			defer cancel()
			agent, source := sourceWithLostResult(ctx, t, tc.rewriteWait, tc.fail)
			next, ok, err := source.Next(ctx)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, "wf-2", next.Config.NodeID)
			agent.mu.Lock()
			assert.Equal(t, tc.requests, agent.requests)
			agent.mu.Unlock()
			if tc.written {
				assert.Equal(t, "wf-1", agent.nextResult(t).nodeID)
			}
			assert.Empty(t, agent.results)
		})
	}
}

// A request argo-agent never answers fails in time, as one to try again.
func TestClient_RequestTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(logging.TestContext(t.Context()), 10*time.Second)
	defer cancel()
	setForTest(t, &requestTimeout, 50*time.Millisecond)
	c := &Client{AgentURL: srv.URL, NameFile: writeNameFile(t)}
	err := c.writeResult(ctx, "wf-1", wfv1.NodeResult{Phase: wfv1.NodeSucceeded})
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "it waited for the caller's context instead")
	assert.True(t, errorsutil.IsTransientErr(ctx, err), err)
}

// TestRun_ClearsOutputPathsBeforeRunning checks that a step's declared
// output paths are cleared of what an earlier step in the actor left before
// its command runs, so a step that writes nothing there reports nothing of
// the earlier step's, and one that writes there reports its own.
func TestRun_ClearsOutputPathsBeforeRunning(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	dir := t.TempDir()
	out, outDir, kept := filepath.Join(dir, "out"), filepath.Join(dir, "out-dir"), filepath.Join(dir, "kept")
	// What an earlier step in the actor left.
	require.NoError(t, os.WriteFile(out, []byte("earlier"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(outDir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(kept, []byte("earlier"), 0o600))
	// A symbolic link is removed, not what it points to.
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(kept, link))

	cleared := filepath.Join(t.TempDir(), "cleared")
	task := shellTask("wf-1", `test ! -e "$OUT" && test ! -e "$DIR" && test ! -L "$LINK" && grep -qx earlier "$KEPT" && touch "$CLEARED"`,
		apiv1.EnvVar{Name: "OUT", Value: out}, apiv1.EnvVar{Name: "DIR", Value: outDir},
		apiv1.EnvVar{Name: "LINK", Value: link}, apiv1.EnvVar{Name: "KEPT", Value: kept},
		apiv1.EnvVar{Name: "CLEARED", Value: cleared})
	task.Template.Outputs.Parameters = []wfv1.Parameter{
		{Name: "msg", ValueFrom: &wfv1.ValueFrom{Path: out}},
		{Name: "link", ValueFrom: &wfv1.ValueFrom{Path: link}},
	}
	task.Template.Outputs.Artifacts = []wfv1.Artifact{{Name: "dir", Path: outDir, Optional: true, ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: "http://127.0.0.1:1/unused"}}}}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.FileExists(t, cleared, "the command did not find the paths cleared: %s", got.result.Message)
	assert.NoFileExists(t, out)
	assert.NoDirExists(t, outDir)
	assert.FileExists(t, kept)

	// A step that writes the path reports its own value.
	task = shellTask("wf-2", `printf mine > "$OUT"`, apiv1.EnvVar{Name: "OUT", Value: out})
	task.Template.Outputs.Parameters = []wfv1.Parameter{{Name: "msg", ValueFrom: &wfv1.ValueFrom{Path: out}}}
	require.NoError(t, os.WriteFile(out, []byte("earlier"), 0o600))
	agent.offers <- task
	got = agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	require.NotNil(t, got.result.Outputs)
	assert.Equal(t, "mine", got.result.Outputs.Parameters[0].Value.String())
}

// TestRun_RefusesOutputPathHoldingTasks checks that an output path that
// would clear the actor's task directories, or is relative, is refused
// before the command runs.
func TestRun_RefusesOutputPathHoldingTasks(t *testing.T) {
	agent := newFakeAgent(t)
	// Everything these paths hold is the test's own, so a broken guard
	// clears nothing else.
	holder := t.TempDir()
	tasksDir := filepath.Join(holder, "actor", "tasks")
	kept := filepath.Join(holder, "kept")
	require.NoError(t, os.WriteFile(kept, nil, 0o600))
	startActorIn(t, agent, time.Second, tasksDir)
	marker := filepath.Join(t.TempDir(), "ran")
	for i, tc := range []struct{ path, message string }{
		{holder, "holds the actor's task directories, " + tasksDir},
		{filepath.Dir(tasksDir), "holds the actor's task directories, " + tasksDir},
		{tasksDir, "holds the actor's task directories, " + tasksDir},
		{"relative/out", "must be absolute in an actor"},
	} {
		task := shellTask(fmt.Sprintf("wf-%d", i), `touch "$MARKER"`, apiv1.EnvVar{Name: "MARKER", Value: marker})
		task.Template.Outputs.Parameters = []wfv1.Parameter{{Name: "msg", ValueFrom: &wfv1.ValueFrom{Path: tc.path}}}
		agent.offers <- task

		got := agent.nextResult(t)
		assert.Equal(t, wfv1.NodeError, got.result.Phase, tc.path)
		assert.Contains(t, got.result.Message, "clear-output-paths", tc.path)
		assert.Contains(t, got.result.Message, tc.message)
		assert.NoFileExists(t, marker, tc.path)
		assert.FileExists(t, kept, tc.path)
	}
}

// outputArtifact is an output artifact saved from path to the store's key.
func outputArtifact(store *fakeStore, name, key, path string) wfv1.Artifact {
	return wfv1.Artifact{
		Name: name, Path: path,
		ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: store.signedURL(key, time.Now())}},
	}
}

// TestRun_OutputPathHoldsWorkingDir checks that clearing an output path
// keeps the directory the command runs in, also when either is reached
// through a symbolic link, and still removes everything an earlier step
// left at the output path.
func TestRun_OutputPathHoldsWorkingDir(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	// Each case's paths are relative to a directory that holds work/stale,
	// work/src/stale and work/src/sub/stale, all left by an earlier step,
	// kept/kept, and the links.
	for i, tc := range []struct {
		name            string
		links           map[string]string
		workingDir, out string
		want            map[string]string
	}{
		{name: "parent", workingDir: "work/src", out: "work", want: map[string]string{"src/mine": "mine\n"}},
		{name: "same", workingDir: "work/src", out: "work/src", want: map[string]string{"mine": "mine\n"}},
		{name: "trailing slash", workingDir: "work/src/", out: "work/", want: map[string]string{"src/mine": "mine\n"}},
		{name: "missing", workingDir: "work/new/dir", out: "work", want: map[string]string{"new/dir/mine": "mine\n"}},
		{name: "working dir through a link", links: map[string]string{"alias": "work"}, workingDir: "alias/src", out: "work", want: map[string]string{"src/mine": "mine\n"}},
		{name: "missing working dir through a link", links: map[string]string{"alias": "work"}, workingDir: "alias/new", out: "work", want: map[string]string{"new/mine": "mine\n"}},
		{name: "output through a link", links: map[string]string{"alias": "."}, workingDir: "work/src", out: "alias/work", want: map[string]string{"src/mine": "mine\n"}},
		// The links are what an earlier step left at the output path, so they
		// go, but what they point to stays.
		{name: "working dir is a link", links: map[string]string{"work/link": "../kept"}, workingDir: "work/link", out: "work", want: map[string]string{"link/mine": "mine\n"}},
		{name: "output is a link", links: map[string]string{"link": "kept"}, workingDir: "link/src", out: "link", want: map[string]string{"src/mine": "mine\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			for _, f := range []string{"work/stale", "work/src/stale", "work/src/sub/stale", "kept/kept"} {
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(base, f)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(base, f), []byte("earlier"), 0o600))
			}
			for link, to := range tc.links {
				require.NoError(t, os.Symlink(to, filepath.Join(base, link)))
			}
			key := fmt.Sprintf("/out-%d", i)
			task := shellTask(fmt.Sprintf("wf-%d", i), "echo mine > mine")
			task.Template.Container.WorkingDir = base + "/" + tc.workingDir
			task.Template.Outputs.Artifacts = []wfv1.Artifact{outputArtifact(store, "out", key, base+"/"+tc.out)}
			agent.offers <- task

			got := agent.nextResult(t)
			require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
			assert.Equal(t, tc.want, tree(t, filepath.Join(base, tc.out)))
			_, saved := store.object(key)
			assert.True(t, saved, "the output was not saved")
			assert.Equal(t, map[string]string{"kept": "earlier"}, tree(t, filepath.Join(base, "kept")))
		})
	}
}

// TestRun_OutputPathInWorkingDir checks that an output path inside the
// workingDir is cleared, and the rest of the workingDir, which an earlier
// step on the same key may have prepared for this one, is not.
func TestRun_OutputPathInWorkingDir(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	work := t.TempDir()
	out := filepath.Join(work, "out")
	require.NoError(t, os.MkdirAll(out, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(out, "stale"), []byte("earlier"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(work, "source"), []byte("earlier"), 0o600))
	task := shellTask("wf-1", "mkdir out && cp source out/copy")
	task.Template.Container.WorkingDir = work
	task.Template.Outputs.Artifacts = []wfv1.Artifact{outputArtifact(store, "out", "/out", out)}
	agent.offers <- task

	got := agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	assert.Equal(t, map[string]string{"source": "earlier", "out/copy": "earlier"}, tree(t, work))
}

// TestRun_OutputPathHoldsExecutorsWorkingDir checks that the executor's own
// working directory, which a command without a workingDir inherits, survives
// a step whose output path holds it, for that step and for the next one.
func TestRun_OutputPathHoldsExecutorsWorkingDir(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	work := filepath.Join(base, "work")
	wd := filepath.Join(work, "src")
	require.NoError(t, os.MkdirAll(wd, 0o755))
	t.Chdir(wd)
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	for i, workingDir := range []string{"", t.TempDir(), ""} {
		require.NoError(t, os.WriteFile(filepath.Join(wd, "stale"), []byte("earlier"), 0o600))
		task := shellTask(fmt.Sprintf("wf-%d", i), `test ! -e "$WD/stale" && echo mine > "$WD/mine" && pwd -P > "$WORK/pwd"`,
			apiv1.EnvVar{Name: "WD", Value: wd}, apiv1.EnvVar{Name: "WORK", Value: work})
		task.Template.Container.WorkingDir = workingDir
		task.Template.Outputs.Artifacts = []wfv1.Artifact{outputArtifact(store, "out", "/out", work)}
		agent.offers <- task

		got := agent.nextResult(t)
		require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
		want := wd
		if workingDir != "" {
			want, err = filepath.EvalSymlinks(workingDir)
			require.NoError(t, err)
		}
		assert.Equal(t, map[string]string{"src/mine": "mine\n", "pwd": want + "\n"}, tree(t, work))
	}
}

// TestRun_RefusesOutputPathHoldingOwnFiles checks that an output path that
// would clear one of the executor's own files, or its task directories
// through a symbolic link, is refused before the command runs.
func TestRun_RefusesOutputPathHoldingOwnFiles(t *testing.T) {
	agent := newFakeAgent(t)
	// Everything these paths hold is the test's own, so a broken guard
	// clears nothing else.
	holder, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	tasksDir, own := filepath.Join(holder, "actor", "tasks"), filepath.Join(holder, "own", "argoexec")
	ownLink := filepath.Join(holder, "etc", "cert")
	for _, dir := range []string{tasksDir, filepath.Dir(own), filepath.Dir(ownLink)} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(own, []byte("binary"), 0o600))
	require.NoError(t, os.Symlink(own, ownLink))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(holder, link))
	startActorIn(t, agent, time.Second, tasksDir, own, ownLink)
	marker := filepath.Join(t.TempDir(), "ran")
	for i, tc := range []struct{ path, message string }{
		{own, "holds the actor's executor's own file " + own},
		{filepath.Dir(own), "holds the actor's executor's own file " + own},
		{filepath.Join(link, "own"), "holds the actor's executor's own file " + own},
		{filepath.Dir(ownLink), "holds the actor's executor's own file " + ownLink},
		{filepath.Join(link, "actor"), "holds the actor's task directories"},
	} {
		task := shellTask(fmt.Sprintf("wf-%d", i), `touch "$MARKER"`, apiv1.EnvVar{Name: "MARKER", Value: marker})
		task.Template.Outputs.Parameters = []wfv1.Parameter{{Name: "msg", ValueFrom: &wfv1.ValueFrom{Path: tc.path}}}
		agent.offers <- task

		got := agent.nextResult(t)
		assert.Equal(t, wfv1.NodeError, got.result.Phase, tc.path)
		assert.Contains(t, got.result.Message, tc.message, tc.path)
		assert.NoFileExists(t, marker, tc.path)
		assert.FileExists(t, own, tc.path)
		assert.FileExists(t, ownLink, tc.path)
		assert.DirExists(t, tasksDir, tc.path)
	}
}

// TestRun_CreatesMissingWorkingDir checks that a workingDir that doesn't
// exist is created, as a container runtime does, also once an input
// artifact has replaced the directory that held it, and that a step whose
// workingDir can't be created says so.
func TestRun_CreatesMissingWorkingDir(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	task := shellTask("wf-missing", "pwd -P > pwd")
	dir := filepath.Join(base, "missing", "dir")
	task.Template.Container.WorkingDir = dir
	agent.offers <- task
	got := agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	assert.Equal(t, map[string]string{"pwd": dir + "\n"}, tree(t, dir))

	in := filepath.Join(base, "in")
	require.NoError(t, os.MkdirAll(filepath.Join(in, "src"), 0o755))
	store.put("/in", tgz(t, map[string]string{"a": "new a", "b": "new b"}))
	task = shellTask("wf-input", "cp ../a copy")
	task.Template.Container.WorkingDir = filepath.Join(in, "src")
	task.Template.Inputs.Artifacts = []wfv1.Artifact{inputArtifact(store, "in", "/in", in, nil)}
	agent.offers <- task
	got = agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	assert.Equal(t, map[string]string{"a": "new a", "b": "new b", "src/copy": "new a"}, tree(t, in))

	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	task = shellTask("wf-file", "true")
	task.Template.Container.WorkingDir = filepath.Join(file, "dir")
	agent.offers <- task
	got = agent.nextResult(t)
	assert.Equal(t, wfv1.NodeError, got.result.Phase)
	assert.Contains(t, got.result.Message, "failed to create the working directory "+filepath.Join(file, "dir"))
}

// fakeStore is an object store reached by pre-signed URL, as S3 is: GET
// and PUT on any path.
type fakeStore struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
}

func newFakeStore(t *testing.T) *fakeStore {
	st := &fakeStore{objects: map[string][]byte{}}
	st.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			data, ok := st.objects[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		case http.MethodPut:
			if r.ContentLength < 0 {
				http.Error(w, "Content-Length required", http.StatusLengthRequired)
				return
			}
			data, _ := io.ReadAll(r.Body)
			st.objects[r.URL.Path] = data
		}
	}))
	t.Cleanup(st.Close)
	return st
}

func (st *fakeStore) put(key string, data []byte) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.objects[key] = data
}

func (st *fakeStore) object(key string) ([]byte, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	data, ok := st.objects[key]
	return data, ok
}

// signedURL is the store's URL of key, signed at signedAt for an hour as
// S3 signs it.
func (st *fakeStore) signedURL(key string, signedAt time.Time) string {
	return fmt.Sprintf("%s%s?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Date=%s&X-Amz-Expires=3600&X-Amz-Signature=abc",
		st.URL, key, signedAt.UTC().Format("20060102T150405Z"))
}

// TestRun_LoadsAndSavesArtifactsByURL checks that an actor's task loads its
// input artifacts to their paths and saves its outputs through the
// pre-signed URLs argo-agent gave it.
func TestRun_LoadsAndSavesArtifactsByURL(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	store.objects["/in"] = []byte("hello")
	dir := t.TempDir()
	in, out := filepath.Join(dir, "inputs", "in.txt"), filepath.Join(dir, "out.txt")
	task := shellTask("wf-1", `tr a-z A-Z < "$IN" > "$OUT"`, apiv1.EnvVar{Name: "IN", Value: in}, apiv1.EnvVar{Name: "OUT", Value: out})
	none := &wfv1.ArchiveStrategy{None: &wfv1.NoneStrategy{}}
	task.Template.Inputs.Artifacts = []wfv1.Artifact{{
		Name: "in", Path: in, Archive: none,
		ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: store.signedURL("/in", time.Now())}},
	}}
	task.Template.Outputs.Artifacts = []wfv1.Artifact{{
		Name: "out", Path: out, Archive: none,
		ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: store.signedURL("/out", time.Now())}},
	}}
	agent.offers <- task

	got := agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	data, ok := store.object("/out")
	require.True(t, ok, "the output was not saved")
	assert.Equal(t, "HELLO", string(data))
	require.NotNil(t, got.result.Outputs)
	require.Len(t, got.result.Outputs.Artifacts, 1)
	assert.Equal(t, "out", got.result.Outputs.Artifacts[0].Name)
	assert.NotNil(t, got.result.Outputs.Artifacts[0].HTTP)
}

func TestRun_RefusesArtifactWithoutURL(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	artifacts := wfv1.Artifacts{{Name: "data", Path: filepath.Join(t.TempDir(), "data"), ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "k"}}}}
	input, output := shellTask("wf-1", "true"), shellTask("wf-2", "true")
	input.Template.Inputs.Artifacts = artifacts
	output.Template.Outputs.Artifacts = artifacts
	for kind, task := range map[string]Task{"input": input, "output": output} {
		agent.offers <- task
		got := agent.nextResult(t)
		assert.Equal(t, wfv1.NodeError, got.result.Phase, kind)
		assert.Contains(t, got.result.Message, kind+` artifact "data": argo-agent gives an actor's artifacts as pre-signed URLs, and gave this one none`)
	}
}

// TestRun_LoadsRawInputArtifact checks that a raw input artifact, whose
// data is in the template, is written to its path.
func TestRun_LoadsRawInputArtifact(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	in := filepath.Join(t.TempDir(), "prompt.txt")
	task := shellTask("wf-1", `grep -qx "write a haiku" "$IN"`, apiv1.EnvVar{Name: "IN", Value: in})
	task.Template.Inputs.Artifacts = []wfv1.Artifact{{
		Name: "prompt", Path: in,
		ArtifactLocation: wfv1.ArtifactLocation{Raw: &wfv1.RawArtifact{Data: "write a haiku\n"}},
	}}
	agent.offers <- task

	got := agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
}

// TestRun_SkipsOptionalInputNotSupplied checks that an optional input
// artifact argo-agent passed on without a location, because the step was
// given none, is skipped, as in a pod.
func TestRun_SkipsOptionalInputNotSupplied(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	in := filepath.Join(t.TempDir(), "data")
	task := shellTask("wf-1", `test ! -e "$IN"`, apiv1.EnvVar{Name: "IN", Value: in})
	task.Template.Inputs.Artifacts = []wfv1.Artifact{{Name: "data", Path: in, Optional: true}}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
}

// tgz is a gzipped tarball of the files, by name, and zipped a zip of them.
func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}))
		_, err := tw.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func zipped(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		f, err := zw.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// inputArtifact is an input artifact loaded from the store's key to path.
func inputArtifact(store *fakeStore, name, key, path string, archive *wfv1.ArchiveStrategy) wfv1.Artifact {
	return wfv1.Artifact{
		Name: name, Path: path, Archive: archive,
		ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: store.signedURL(key, time.Now())}},
	}
}

// tree is the content of each file beneath path, by its path relative to
// it; "." is path itself if it is a file.
func tree(t *testing.T, path string) map[string]string {
	t.Helper()
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(path, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		files[rel] = string(data)
		return err
	}))
	return files
}

// TestRun_InputReplacesAnything checks that an input artifact, a file or a
// directory, replaces a file, a directory or a symbolic link at its path,
// without touching what the link points to and leaving nothing beside it.
func TestRun_InputReplacesAnything(t *testing.T) {
	earlier := map[string]func(t *testing.T, in, elsewhere string){
		"nothing": func(*testing.T, string, string) {},
		"file": func(t *testing.T, in, _ string) {
			require.NoError(t, os.WriteFile(in, []byte("earlier"), 0o600))
		},
		"directory": func(t *testing.T, in, _ string) {
			require.NoError(t, os.MkdirAll(filepath.Join(in, "sub"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(in, "sub", "stale"), []byte("earlier"), 0o600))
		},
		"link": func(t *testing.T, in, elsewhere string) {
			require.NoError(t, os.Symlink(elsewhere, in))
		},
		"directory holding a link": func(t *testing.T, in, elsewhere string) {
			require.NoError(t, os.MkdirAll(in, 0o755))
			require.NoError(t, os.Symlink(elsewhere, filepath.Join(in, "link")))
		},
	}
	dir := map[string]string{"src/a": "new a", "src/b": "new b"}
	several := map[string]string{"a": "new a", "b": "new b"}
	loaded := map[string]struct {
		object  func(t *testing.T) []byte
		archive *wfv1.ArchiveStrategy
		want    map[string]string
	}{
		"file":             {func(*testing.T) []byte { return []byte("loaded") }, &wfv1.ArchiveStrategy{None: &wfv1.NoneStrategy{}}, map[string]string{".": "loaded"}},
		"tarred file":      {func(t *testing.T) []byte { return tgz(t, map[string]string{"f": "loaded"}) }, nil, map[string]string{".": "loaded"}},
		"tarred directory": {func(t *testing.T) []byte { return tgz(t, dir) }, nil, several},
		"several tarred":   {func(t *testing.T) []byte { return tgz(t, several) }, nil, several},
		"zipped directory": {func(t *testing.T) []byte { return zipped(t, several) }, &wfv1.ArchiveStrategy{Zip: &wfv1.ZipStrategy{}}, several},
	}
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	// All in one task: each takes a second to run.
	type input struct{ base, elsewhere string }
	inputs := map[string]input{}
	task := shellTask("wf-1", "true")
	for before, leave := range earlier {
		for after, tc := range loaded {
			name := after + " over " + before
			in := input{base: t.TempDir(), elsewhere: t.TempDir()}
			inputs[name] = in
			path, key := filepath.Join(in.base, "in"), "/"+strconv.Itoa(len(inputs))
			require.NoError(t, os.WriteFile(filepath.Join(in.elsewhere, "kept"), []byte("kept"), 0o600))
			leave(t, path, in.elsewhere)
			store.put(key, tc.object(t))
			task.Template.Inputs.Artifacts = append(task.Template.Inputs.Artifacts, inputArtifact(store, "in-"+strconv.Itoa(len(inputs)), key, path, tc.archive))
		}
	}
	agent.offers <- task
	got := agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	for before := range earlier {
		for after, tc := range loaded {
			name := after + " over " + before
			t.Run(name, func(t *testing.T) {
				in := inputs[name]
				assert.Equal(t, tc.want, tree(t, filepath.Join(in.base, "in")))
				assert.Equal(t, map[string]string{"kept": "kept"}, tree(t, in.elsewhere))
				entries, err := os.ReadDir(in.base)
				require.NoError(t, err)
				assert.Len(t, entries, 1, "nothing is left beside the artifact")
			})
		}
	}
}

// TestRun_InputIgnoresLeftoverDirectory checks that what a load that was cut
// short left beside an artifact's path isn't merged into a later load.
func TestRun_InputIgnoresLeftoverDirectory(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	in := filepath.Join(t.TempDir(), "in")
	require.NoError(t, os.MkdirAll(in+".tmpdir", 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(in+".tmpdir", "stale"), []byte("earlier"), 0o600))
	store.put("/in", tgz(t, map[string]string{"a": "new a", "b": "new b"}))
	task := shellTask("wf-1", "true")
	task.Template.Inputs.Artifacts = []wfv1.Artifact{inputArtifact(store, "in", "/in", in, nil)}
	agent.offers <- task

	got := agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	assert.Equal(t, map[string]string{"a": "new a", "b": "new b"}, tree(t, in))
}

// TestRun_InputKeepsExistingPathWhenLoadFails checks that what is at an
// input artifact's path stays until the artifact is loaded and unpacked.
func TestRun_InputKeepsExistingPathWhenLoadFails(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	base := t.TempDir()
	in := filepath.Join(base, "in")
	require.NoError(t, os.MkdirAll(in, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(in, "f"), []byte("earlier"), 0o600))
	store.put("/corrupt", []byte("not a tarball"))
	for i, key := range []string{"/missing", "/corrupt"} {
		task := shellTask(fmt.Sprintf("wf-%d", i), "true")
		task.Template.Inputs.Artifacts = []wfv1.Artifact{inputArtifact(store, "in", key, in, &wfv1.ArchiveStrategy{Tar: &wfv1.TarStrategy{}})}
		agent.offers <- task
		assert.Equal(t, wfv1.NodeError, agent.nextResult(t).result.Phase, key)
		assert.Equal(t, map[string]string{"in/f": "earlier"}, tree(t, base), key)
	}
}

// TestRun_NestedInputs checks that an input artifact inside another one's
// path is kept, whichever order the template declares them in, as a pod's
// mounts are.
func TestRun_NestedInputs(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	store.put("/outer", tgz(t, map[string]string{"a": "outer a", "inner/stale": "outer"}))
	store.put("/inner", tgz(t, map[string]string{"x": "inner x", "y": "inner y"}))
	for i := range 2 {
		work := filepath.Join(t.TempDir(), "work")
		require.NoError(t, os.MkdirAll(filepath.Join(work, "inner"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(work, "inner", "earlier"), nil, 0o600))
		task := shellTask(fmt.Sprintf("wf-%d", i), "true")
		arts := []wfv1.Artifact{
			inputArtifact(store, "outer", "/outer", work, nil),
			inputArtifact(store, "inner", "/inner", filepath.Join(work, "inner"), nil),
		}
		if i == 1 {
			slices.Reverse(arts)
		}
		task.Template.Inputs.Artifacts = arts
		agent.offers <- task
		got := agent.nextResult(t)
		require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
		assert.Equal(t, map[string]string{"a": "outer a", "inner/x": "inner x", "inner/y": "inner y"}, tree(t, work))
	}
}

// TestRun_InputReplacesWorkingDirectory checks that a command without a
// workingDir still runs in the executor's own once an input artifact has
// replaced it.
func TestRun_InputReplacesWorkingDirectory(t *testing.T) {
	wd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(wd, "stale"), nil, 0o600))
	t.Chdir(wd)
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	store.put("/in", tgz(t, map[string]string{"a": "new a", "b": "new b"}))
	task := shellTask("wf-1", `grep -q "new a" a && test ! -e stale && test "$(pwd -P)" = "$WD"`, apiv1.EnvVar{Name: "WD", Value: wd})
	task.Template.Inputs.Artifacts = []wfv1.Artifact{inputArtifact(store, "in", "/in", wd, nil)}
	agent.offers <- task
	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
}

// TestRun_RefusesInputPath checks that an input artifact that would replace
// the actor's task directories, the executor's own files or another input
// artifact is refused, also when its path reaches them through a symbolic
// link. Everything the paths hold is the test's own.
func TestRun_RefusesInputPath(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	holder, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	tasksDir, own := filepath.Join(holder, "actor", "tasks"), filepath.Join(holder, "own", "argoexec")
	data := filepath.Join(holder, "data")
	for _, dir := range []string{tasksDir, filepath.Dir(own), data} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(own, []byte("binary"), 0o600))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(holder, link))
	startActorIn(t, agent, time.Second, tasksDir, own)
	store.put("/in", tgz(t, map[string]string{"a": "new a", "b": "new b"}))
	for i, tc := range []struct{ path, message string }{
		{holder, "overlaps the actor's task directories"},
		{tasksDir, "overlaps the actor's task directories"},
		{filepath.Join(tasksDir, "other", "in"), "overlaps the actor's task directories"},
		{filepath.Join(link, "actor"), "overlaps the actor's task directories"},
		{own, "holds the actor's executor's own file"},
		{filepath.Join(link, "own"), "holds the actor's executor's own file"},
		{"relative/in", "must be absolute in an actor"},
	} {
		task := shellTask(fmt.Sprintf("wf-%d", i), "true")
		task.Template.Inputs.Artifacts = []wfv1.Artifact{inputArtifact(store, "in", "/in", tc.path, nil)}
		agent.offers <- task
		got := agent.nextResult(t)
		assert.Equal(t, wfv1.NodeError, got.result.Phase, tc.path)
		assert.Contains(t, got.result.Message, tc.message, tc.path)
		assert.FileExists(t, own, tc.path)
		assert.DirExists(t, tasksDir, tc.path)
	}

	// The second path is as deep as the first, but through the link it is
	// the directory that holds it.
	task := shellTask("wf-same", "true")
	first := filepath.Join(data, "first")
	task.Template.Inputs.Artifacts = []wfv1.Artifact{
		inputArtifact(store, "first", "/in", first, nil),
		inputArtifact(store, "second", "/in", filepath.Join(link, "data"), nil),
	}
	task.Template.Inputs.Artifacts[1].Path = deepen(t, link, "data", strings.Count(first, "/"))
	agent.offers <- task
	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeError, got.result.Phase)
	assert.Contains(t, got.result.Message, `holds input artifact "first"`)
	assert.Equal(t, map[string]string{"a": "new a", "b": "new b"}, tree(t, first))
}

// deepen is a path of at least depth separators that reaches name in the
// directory dir links to, through links of that directory to itself.
func deepen(t *testing.T, dir, name string, depth int) string {
	t.Helper()
	require.NoError(t, os.Symlink(".", filepath.Join(dir, "self")))
	for strings.Count(dir, "/") < depth {
		dir = filepath.Join(dir, "self")
	}
	return filepath.Join(dir, name)
}

// TestRun_SignedURLExpired checks that a step that outlives its output's
// URL says so, rather than the store's refusal.
func TestRun_SignedURLExpired(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	out := filepath.Join(t.TempDir(), "out")
	task := shellTask("wf-1", `echo hi > "$OUT"`, apiv1.EnvVar{Name: "OUT", Value: out})
	task.Template.Outputs.Artifacts = []wfv1.Artifact{{
		Name: "out", Path: out,
		ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: store.signedURL("/out", time.Now().Add(-2*time.Hour))}},
	}}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeError, got.result.Phase)
	assert.Contains(t, got.result.Message, "cannot save outputs: the signed URL expired after 1h0m0s")
	_, saved := store.object("/out")
	assert.False(t, saved)
}

// syncBuffer is a buffer the actor's goroutines may log to together.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestRun_SignedURLNotLeaked checks that the signature of an artifact's URL,
// with which anyone could load or replace the object until it expires, is in
// neither the result nor the log of a task whose download or upload failed: an
// actor's output is copied to its worker pod's log.
func TestRun_SignedURLNotLeaked(t *testing.T) {
	t.Setenv("EXECUTOR_RETRY_BACKOFF_DURATION", "1ms")
	t.Setenv("EXECUTOR_RETRY_BACKOFF_STEPS", "2")
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer store.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	file := filepath.Join(t.TempDir(), "file")
	artifact := func(base, key string) wfv1.Artifact {
		url := (&fakeStore{Server: &httptest.Server{URL: base}}).signedURL(key, time.Now())
		return wfv1.Artifact{
			Name: "data", Path: file, Archive: &wfv1.ArchiveStrategy{None: &wfv1.NoneStrategy{}},
			ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: url}},
		}
	}
	for name, tc := range map[string]struct {
		base, want string
		add        func(*Task, wfv1.Artifact)
	}{
		"upload refused":       {store.URL, "503", func(task *Task, art wfv1.Artifact) { task.Template.Outputs.Artifacts = wfv1.Artifacts{art} }},
		"upload unreachable":   {gone.URL, "connection refused", func(task *Task, art wfv1.Artifact) { task.Template.Outputs.Artifacts = wfv1.Artifacts{art} }},
		"download refused":     {store.URL, "503", func(task *Task, art wfv1.Artifact) { task.Template.Inputs.Artifacts = wfv1.Artifacts{art} }},
		"download unreachable": {gone.URL, "connection refused", func(task *Task, art wfv1.Artifact) { task.Template.Inputs.Artifacts = wfv1.Artifacts{art} }},
	} {
		t.Run(name, func(t *testing.T) {
			var logs syncBuffer
			ctx := logging.WithLogger(t.Context(), logging.NewSlogLoggerCustom(logging.Debug, logging.JSON, &logs))
			agent := newFakeAgent(t)
			startActorLogging(ctx, t, agent, time.Second, t.TempDir())
			task := shellTask("wf-1", `echo hi > "$FILE"`, apiv1.EnvVar{Name: "FILE", Value: file})
			tc.add(&task, artifact(tc.base, "/bucket/object"))
			agent.offers <- task

			got := agent.nextResult(t)
			assert.Equal(t, wfv1.NodeError, got.result.Phase)
			assert.Contains(t, got.result.Message, tc.want)
			assert.NotContains(t, got.result.Message, "X-Amz-Signature")
			assert.Contains(t, logs.String(), tc.want, "the failure is logged")
			for line := range strings.Lines(logs.String()) {
				assert.NotContains(t, line, "X-Amz-Signature")
			}
		})
	}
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
	nameFile := writeNameFile(t)
	c := &Client{AgentURL: "http://" + actors.AgentKeyPlaceholder + "-agent.ns.svc:9090", NameFile: nameFile}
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

// archiveLogsTo makes task archive main's log to the store's key, as
// argo-agent gives it: the pre-signed URL of the log as the archive
// location.
func archiveLogsTo(task *Task, store *fakeStore, key string) {
	task.Template.ArchiveLocation = &wfv1.ArtifactLocation{
		ArchiveLogs: new(true),
		HTTP:        &wfv1.HTTPArtifact{URL: store.signedURL(key, time.Now())},
	}
}

// requireArchivedLog checks that the result reports main's log, saved to
// the store's key with the lines want, through its pre-signed URL. Lines
// written to stdout and stderr are in the order each was written, but not
// in order with each other's.
func requireArchivedLog(t *testing.T, store *fakeStore, got result, key string, want ...string) {
	t.Helper()
	data, ok := store.object(key)
	require.True(t, ok, "main's log was not saved: %s", got.result.Message)
	assert.ElementsMatch(t, want, strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"))
	require.NotNil(t, got.result.Outputs)
	i := slices.IndexFunc(got.result.Outputs.Artifacts, func(a wfv1.Artifact) bool { return a.Name == "main-logs" })
	require.GreaterOrEqual(t, i, 0, "the result reports no main-logs artifact")
	art := got.result.Outputs.Artifacts[i]
	require.NotNil(t, art.HTTP)
	assert.True(t, strings.HasPrefix(art.HTTP.URL, store.URL+key+"?"), "saved through the URL argo-agent gave: %s", art.HTTP.URL)
}

// TestRun_ArchivesLogs checks that a task that archives its logs saves
// main's stdout and stderr, combined as a pod's are, through the URL
// argo-agent gave as its archive location, and reports them as a pod's
// main-logs artifact.
func TestRun_ArchivesLogs(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	task := shellTask("wf-1", "echo out; echo err >&2")
	archiveLogsTo(&task, store, "/wf/wf-1/main.log")
	agent.offers <- task

	got := agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	requireArchivedLog(t, store, got, "/wf/wf-1/main.log", "out", "err")
}

// TestRun_ArchivesLogsOfFailedTask checks that main's log is archived when
// its command fails, and when it is stopped at its deadline, with what it
// wrote until then.
func TestRun_ArchivesLogsOfFailedTask(t *testing.T) {
	for _, tc := range []struct {
		name, script, message string
		deadline              time.Duration
	}{
		{name: "command fails", script: "echo failing; exit 3", message: "main: Error (exit code 3)"},
		{name: "deadline", script: "echo failing; sleep 30", message: common.DeadlineExceededMessage, deadline: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := newFakeAgent(t)
			store := newFakeStore(t)
			startActor(t, agent, time.Second)
			task := shellTask("wf-1", tc.script)
			if tc.deadline != 0 {
				// Sent in whole seconds, so up to a second sooner.
				task.Deadline = &metav1.Time{Time: time.Now().Add(tc.deadline)}
			}
			archiveLogsTo(&task, store, "/main.log")
			agent.offers <- task

			got := agent.nextResult(t)
			assert.Equal(t, wfv1.NodeFailed, got.result.Phase)
			assert.Equal(t, tc.message, got.result.Message)
			requireArchivedLog(t, store, got, "/main.log", "failing")
		})
	}
}

// TestRun_ArchiveLogsWithoutURL checks that a task told to archive its
// logs without a URL to save them to says so: an actor holds no
// credentials to reach the repository itself.
func TestRun_ArchiveLogsWithoutURL(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	task := shellTask("wf-1", "echo hi")
	task.Template.ArchiveLocation = &wfv1.ArtifactLocation{ArchiveLogs: new(true), S3: &wfv1.S3Artifact{Key: "k"}}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeError, got.result.Phase)
	assert.Contains(t, got.result.Message, "main's log: argo-agent gives an actor's archived log a pre-signed URL, and gave this one none")
}

// A control poll answered 404 or 410 means the task has left the task set:
// it was interrupted. Another error is not.
func TestClient_InterruptedWhenTaskGone(t *testing.T) {
	for _, tc := range []struct {
		status      int
		interrupted bool
	}{
		{http.StatusNotFound, true},
		{http.StatusGone, true},
		{http.StatusServiceUnavailable, false},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "answered", tc.status)
			}))
			t.Cleanup(srv.Close)
			c := &Client{AgentURL: srv.URL, NameFile: writeNameFile(t)}
			interrupted, err := c.interrupted(logging.TestContext(t.Context()), "wf-1", time.Second)
			assert.Equal(t, tc.interrupted, interrupted)
			if tc.interrupted {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// failingSource fails to yield a task.
type failingSource struct{ err error }

func (s failingSource) Next(context.Context) (executor.Task, bool, error) {
	return executor.Task{}, false, s.err
}

// TestRunTasks checks that the actor stops, with the source's error, when
// its source fails before the actor is deleted, and stops with no other
// error than its context's once it is.
func TestRunTasks(t *testing.T) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	sourceFailed := errors.New("source failed")
	err := runTasks(ctx, &executor.Harness{Source: failingSource{sourceFailed}, Role: executor.ActorRole})
	require.ErrorIs(t, err, sourceFailed)
	require.EqualError(t, err, "stopped taking tasks: source failed")

	cancel()
	err = runTasks(ctx, &executor.Harness{Source: failingSource{sourceFailed}, Role: executor.ActorRole})
	assert.ErrorIs(t, err, context.Canceled)
}

// TestRun_StopsPreparing checks that a task interrupted, or past its
// deadline, while it loads an input artifact ends at once, without its command
// running.
func TestRun_StopsPreparing(t *testing.T) {
	for name, tc := range map[string]struct {
		deadline time.Duration
		message  string
	}{
		"interrupted": {message: "the task was interrupted"},
		"deadline":    {deadline: 2 * time.Second, message: common.DeadlineExceededMessage},
	} {
		t.Run(name, func(t *testing.T) {
			loading := make(chan struct{}, 1)
			// Never answers.
			store := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				loading <- struct{}{}
				<-r.Context().Done()
			}))
			t.Cleanup(store.Close)
			agent := newFakeAgent(t)
			startActor(t, agent, time.Second)
			marker := filepath.Join(t.TempDir(), "ran")
			task := shellTask("wf-1", `touch "$MARKER"`, apiv1.EnvVar{Name: "MARKER", Value: marker})
			task.Template.Inputs.Artifacts = []wfv1.Artifact{{
				Name: "in", Path: filepath.Join(t.TempDir(), "in"),
				ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: store.URL + "/in"}},
			}}
			if tc.deadline != 0 {
				task.Deadline = &metav1.Time{Time: time.Now().Add(tc.deadline)}
			}
			agent.offers <- task
			<-loading
			if tc.deadline == 0 {
				close(agent.interrupt("wf-1"))
			}

			got := agent.nextResult(t)
			assert.Equal(t, wfv1.NodeFailed, got.result.Phase)
			assert.Equal(t, tc.message, got.result.Message)
			assert.NoFileExists(t, marker)
		})
	}
}

// TestRun_InputMode checks that an input artifact gets its mode.
func TestRun_InputMode(t *testing.T) {
	agent := newFakeAgent(t)
	store := newFakeStore(t)
	startActor(t, agent, time.Second)
	store.put("/in", []byte("#!/bin/sh\nexit 0\n"))
	in := filepath.Join(t.TempDir(), "in")
	task := shellTask("wf-1", `"$IN"`, apiv1.EnvVar{Name: "IN", Value: in})
	art := inputArtifact(store, "in", "/in", in, &wfv1.ArchiveStrategy{None: &wfv1.NoneStrategy{}})
	art.Mode = new(int32(0o750))
	task.Template.Inputs.Artifacts = []wfv1.Artifact{art}
	agent.offers <- task

	got := agent.nextResult(t)
	require.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	info, err := os.Stat(in)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
}

// TestRun_TaskFiles checks that a task doesn't see files an earlier executor
// left in its directory, and that nothing of it is left once it is over.
func TestRun_TaskFiles(t *testing.T) {
	agent := newFakeAgent(t)
	tasksDir := t.TempDir()
	paths, err := executor.ActorTaskPaths(tasksDir, "wf-1")
	require.NoError(t, err)
	stale := filepath.Join(paths.Staging, "stale")
	require.NoError(t, os.MkdirAll(paths.Staging, 0o755))
	require.NoError(t, os.WriteFile(stale, nil, 0o600))
	startActorIn(t, agent, time.Second, tasksDir)
	agent.offers <- shellTask("wf-1", `test ! -e "$STALE"`, apiv1.EnvVar{Name: "STALE", Value: stale})

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeSucceeded, got.result.Phase, got.result.Message)
	assert.Eventually(t, func() bool {
		entries, err := os.ReadDir(tasksDir)
		return err == nil && len(entries) == 0
	}, 5*time.Second, 10*time.Millisecond, "the task's files are left behind")
}

// TestRun_CommandNotFound checks that a task whose command can't start ends in
// error, and gives an output parameter no value, not even its default.
func TestRun_CommandNotFound(t *testing.T) {
	agent := newFakeAgent(t)
	startActor(t, agent, time.Second)
	task := shellTask("wf-1", "")
	task.Template.Container.Command = []string{"/no/such/command"}
	task.Template.Outputs.Parameters = []wfv1.Parameter{{Name: "p", ValueFrom: &wfv1.ValueFrom{
		Path: filepath.Join(t.TempDir(), "out"), Default: wfv1.AnyStringPtr("default"),
	}}}
	agent.offers <- task

	got := agent.nextResult(t)
	assert.Equal(t, wfv1.NodeError, got.result.Phase)
	assert.Contains(t, got.result.Message, "/no/such/command")
	require.NotNil(t, got.result.Outputs)
	require.Len(t, got.result.Outputs.Parameters, 1)
	assert.Nil(t, got.result.Outputs.Parameters[0].Value)
}

// TestTaskChannel_WatchesAfterFailedPoll checks that a failed control poll
// doesn't end the watch for the task's interruption.
func TestTaskChannel_WatchesAfterFailedPoll(t *testing.T) {
	setForTest(t, &retryInterval, 10*time.Millisecond)
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if polls.Add(1) == 1 {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "gone", http.StatusGone)
	}))
	t.Cleanup(srv.Close)
	ch := (&Client{AgentURL: srv.URL, NameFile: writeNameFile(t)}).newTaskChannel(logging.TestContext(t.Context()), "wf-1")
	defer ch.end()
	select {
	case <-ch.Interrupted():
	case <-time.After(5 * time.Second):
		t.Fatal("the interruption was missed")
	}
}

// TestClient_LongPollsWait checks that both long polls tell argo-agent how
// long it may hold them: without it each would be answered, and sent again, at
// once.
func TestClient_LongPollsWait(t *testing.T) {
	var waits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		waits = append(waits, r.URL.Query().Get(WaitParam))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	ctx := logging.TestContext(t.Context())
	c := &Client{AgentURL: srv.URL, NameFile: writeNameFile(t)}
	_, err := c.nextTask(ctx)
	require.NoError(t, err)
	_, err = c.interrupted(ctx, "wf-1", 7*time.Second)
	require.NoError(t, err)
	assert.Equal(t, []string{pollWait.String(), "7s"}, waits)
}

// TestTaskConfig checks that everything argo-agent sends of a task reaches the
// executor.
func TestTaskConfig(t *testing.T) {
	deadline := metav1.NewTime(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	task := Task{
		NodeID:                    "wf-1",
		Namespace:                 "my-ns",
		WorkflowName:              "wf",
		WorkflowUID:               "uid",
		Template:                  wfv1.Template{Name: "main"},
		IncludeScriptOutput:       true,
		Deadline:                  &deadline,
		TraceContext:              map[string]string{"traceparent": "00-1-2-01"},
		ProgressPatchTickDuration: &metav1.Duration{Duration: time.Minute},
		ProgressFileTickDuration:  &metav1.Duration{Duration: time.Second},
	}
	assert.Equal(t, executor.TaskConfig{
		Namespace:                 "my-ns",
		WorkflowName:              "wf",
		WorkflowUID:               "uid",
		NodeID:                    "wf-1",
		Template:                  wfv1.Template{Name: "main"},
		IncludeScriptOutput:       true,
		Deadline:                  deadline.Time,
		TraceContext:              map[string]string{"traceparent": "00-1-2-01"},
		ProgressFile:              "/run/progress",
		ProgressPatchTickDuration: time.Minute,
		ProgressFileTickDuration:  time.Second,
	}, task.config(executor.TaskPaths{VarRunArgo: "/run"}))
}

// TestUnstorableResult checks that the short result written in place of one
// that can't be stored keeps the step's own failure, exit code and progress.
func TestUnstorableResult(t *testing.T) {
	exitCode, big := "3", "big"
	outputs := &wfv1.Outputs{ExitCode: &exitCode, Result: &big, Parameters: []wfv1.Parameter{{Name: "p"}}}
	onlyExitCode := &wfv1.Outputs{ExitCode: &exitCode}
	assert.Equal(t, wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: "exit 3; " + unstorableReason, Progress: "1/2", Outputs: onlyExitCode},
		unstorableResult(wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: "exit 3", Progress: "1/2", Outputs: outputs}))
	assert.Equal(t, wfv1.NodeResult{Phase: wfv1.NodeError, Message: unstorableReason, Progress: "2/2", Outputs: onlyExitCode},
		unstorableResult(wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Progress: "2/2", Outputs: outputs}))
}

// TestUnstorableResultCutsMessage checks that only the start of a long
// message is kept, cut between characters, so the short result can be stored.
func TestUnstorableResultCutsMessage(t *testing.T) {
	start := strings.Repeat("x", maxKeptMessageBytes-1)
	for name, tc := range map[string]struct{ message, kept string }{
		"at the limit":        {start + "y", start + "y"},
		"over the limit":      {start + "yz", start + "y..."},
		"through a character": {start + "é", start + "..."},
	} {
		t.Run(name, func(t *testing.T) {
			short := unstorableResult(wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: tc.message})
			assert.Equal(t, tc.kept+"; "+unstorableReason, short.Message)
		})
	}
}
