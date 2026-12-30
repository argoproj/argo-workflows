//go:build actors

package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/test/e2e/fixtures"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// ActorsSuite runs actor templates (`make test-actors`) on the fake Agent
// Substrate of the actors profile (test/e2e/fakesubstrate), which runs each
// actor as a pod, and whose test controls make it unavailable, crash an
// actor or delete one.
type ActorsSuite struct {
	fixtures.E2ESuite
}

func TestActorsSuite(t *testing.T) {
	suite.Run(t, new(ActorsSuite))
}

// actorImage is the image the tests' actors are created from.
const actorImage = "alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"

// actorTimeout bounds the wait for a workflow with actor steps: a new actor
// pulls its image.
const actorTimeout = 3 * time.Minute

// fakeControl calls one of the fake Agent Substrate's test controls
// (test/e2e/fakesubstrate) through the API server's service proxy, and
// returns its answer.
func (s *ActorsSuite) fakeControl(path string, params map[string]string) (string, error) {
	ctx := logging.TestContext(s.T().Context())
	body, err := s.KubeClient.CoreV1().Services(fixtures.Namespace).ProxyGet("http", "fake-substrate", "8081", path, params).DoRaw(ctx)
	return string(body), err
}

// mustFakeControl is fakeControl for a control that must succeed.
func (s *ActorsSuite) mustFakeControl(path string, params map[string]string) string {
	t := s.T()
	t.Helper()
	body, err := s.fakeControl(path, params)
	require.NoError(t, err, "fake Agent Substrate control %s", path)
	return body
}

// setUnavailable makes the fake's control API answer every call
// Unavailable, or answer again.
func (s *ActorsSuite) setUnavailable(unavailable bool) {
	value := "false"
	if unavailable {
		value = "true"
	}
	s.mustFakeControl("/unavailable", map[string]string{"value": value})
}

// fakeActorState returns the state of an actor in the fake, such as
// ACTOR_STATE_SUSPENDED, and false if the fake has no such actor.
func (s *ActorsSuite) fakeActorState(name string) (string, bool) {
	t := s.T()
	t.Helper()
	state, err := s.fakeControl("/actor-state", map[string]string{"name": name})
	if apierr.IsNotFound(err) {
		return "", false
	}
	require.NoError(t, err, "the state of actor %s", name)
	return state, true
}

// actorNodes returns the workflow's Actor nodes, by display name.
func actorNodes(status *wfv1.WorkflowStatus) map[string]wfv1.NodeStatus {
	nodes := map[string]wfv1.NodeStatus{}
	for _, n := range status.Nodes {
		if n.Type == wfv1.NodeTypeActor {
			nodes[n.DisplayName] = n
		}
	}
	return nodes
}

// actorTaskOut reports whether the actor node is running its task: argo-agent
// has handed the task out to the actor, which is then running.
func actorTaskOut(n *wfv1.NodeStatus) bool {
	return n != nil && n.Phase == wfv1.NodeRunning && n.ActorTask != nil && n.ActorTask.TaskResultUID != ""
}

func (s *ActorsSuite) TestActorStepWithOutputs() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-outputs-
spec:
  entrypoint: main
  templates:
  # A step's result is captured only when something refers to it, as for
  # pod steps.
  - name: main
    steps:
    - - name: run
        template: actor
    outputs:
      parameters:
      - name: result
        valueFrom:
          parameter: "{{steps.run.outputs.result}}"
  - name: actor
    actor:
      image: `+actorImage+`
      command: [sh]
      source: |
        printf hello > /tmp/message
        echo from-the-actor
    outputs:
      parameters:
      - name: message
        valueFrom:
          path: /tmp/message
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			nodes := actorNodes(status)
			require.Len(t, nodes, 1)
			for _, n := range nodes {
				assert.Equal(t, wfv1.NodeSucceeded, n.Phase)
				require.NotNil(t, n.Outputs)
				require.NotNil(t, n.Outputs.Result)
				assert.Equal(t, "from-the-actor", *n.Outputs.Result)
				require.Len(t, n.Outputs.Parameters, 1)
				assert.Equal(t, "hello", n.Outputs.Parameters[0].Value.String())
				require.NotNil(t, n.ActorTask)
				assert.NotEmpty(t, n.ActorTask.ActorName)
			}
		})
}

// TestKeyedActorReused checks that steps with one key run in one actor,
// which keeps its files and its processes from one step to the next.
func (s *ActorsSuite) TestKeyedActorReused() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-keyed-
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: first
        template: first
    - - name: second
        template: second
    outputs:
      parameters:
      - name: result
        valueFrom:
          parameter: "{{steps.second.outputs.result}}"
  - name: first
    actor:
      key: session
      image: `+actorImage+`
      command: [sh]
      source: |
        mkdir -p /work
        echo "from the first step" > /work/state
        (sleep 600) > /dev/null 2>&1 &
        echo $! > /work/pid
  - name: second
    actor:
      key: session
      command: [sh]
      source: |
        cat /work/state
        kill -0 "$(cat /work/pid)" && echo still-running
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			nodes := actorNodes(status)
			require.Len(t, nodes, 2)
			first, second := nodes["first"], nodes["second"]
			require.NotNil(t, first.ActorTask)
			require.NotNil(t, second.ActorTask)
			assert.Equal(t, first.ActorTask.ActorName, second.ActorTask.ActorName, "both steps ran in one actor")
			require.NotNil(t, second.Outputs)
			require.NotNil(t, second.Outputs.Result)
			assert.Equal(t, "from the first step\nstill-running", *second.Outputs.Result)
			keyed := slices.IndexFunc(status.Actors, func(a wfv1.ActorStatus) bool { return a.Key == "session" })
			require.GreaterOrEqual(t, keyed, 0, "status.actors records the keyed actor")
			assert.Equal(t, first.ActorTask.ActorName, status.Actors[keyed].Name)
		})
}

// mixedWorkflow has a pod step and an actor step, independent of each
// other, and the actor step's pendingTimeout.
func mixedWorkflow(pendingTimeout string) string {
	return `
metadata:
  generateName: actor-mixed-
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: pod
        template: pod
      - name: actor
        template: actor
    outputs:
      parameters:
      - name: result
        valueFrom:
          parameter: "{{tasks.actor.outputs.result}}"
  - name: pod
    container:
      image: argoproj/argosay:v2
      args: [echo, from-a-pod]
  - name: actor
    pendingTimeout: ` + pendingTimeout + `
    actor:
      image: ` + actorImage + `
      command: [sh, -c, "echo from-an-actor"]
`
}

// TestKeyedActorReusesOutputPath checks that two steps on one key may
// declare the same output path: each reports what it wrote, and the
// second's path is cleared of the first's file before it runs.
func (s *ActorsSuite) TestKeyedActorReusesOutputPath() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-output-path-
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: first
        template: write
        arguments:
          parameters:
          - name: value
            value: one
    - - name: second
        template: write
        arguments:
          parameters:
          - name: value
            value: two
  - name: write
    inputs:
      parameters:
      - name: value
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c]
      args:
      - |
        mkdir -p /work
        if [ -e /work/result.json ]; then echo "stale: $(cat /work/result.json)"; exit 1; fi
        echo '{"value": "{{inputs.parameters.value}}"}' > /work/result.json
    outputs:
      parameters:
      - name: result
        valueFrom:
          path: /work/result.json
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			for name, want := range map[string]string{"first": `{"value": "one"}`, "second": `{"value": "two"}`} {
				n := status.Nodes.FindByDisplayName(name)
				require.NotNil(t, n, name)
				require.NotNil(t, n.Outputs, name)
				require.Len(t, n.Outputs.Parameters, 1, name)
				assert.Equal(t, want, n.Outputs.Parameters[0].Value.String(), name)
			}
		})
}

func (s *ActorsSuite) TestPodAndActorSteps() {
	s.Given().
		Workflow(mixedWorkflow("2m")).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			pod := status.Nodes.FindByDisplayName("pod")
			require.NotNil(t, pod)
			assert.Equal(t, wfv1.NodeTypePod, pod.Type)
			assert.Equal(t, wfv1.NodeSucceeded, pod.Phase)
			actor := status.Nodes.FindByDisplayName("actor")
			require.NotNil(t, actor)
			assert.Equal(t, wfv1.NodeTypeActor, actor.Type)
			assert.Equal(t, wfv1.NodeSucceeded, actor.Phase)
			require.NotNil(t, actor.Outputs)
			require.NotNil(t, actor.Outputs.Result)
			assert.Equal(t, "from-an-actor", *actor.Outputs.Result)
		})
}

// TestSubstrateUnavailable checks that while Agent Substrate is unavailable
// a pod step runs as usual, and an actor step waits Pending until its
// pendingTimeout fails it.
func (s *ActorsSuite) TestSubstrateUnavailable() {
	s.setUnavailable(true)
	defer s.setUnavailable(false)
	s.Given().
		Workflow(mixedWorkflow("30s")).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			pod := wf.Status.Nodes.FindByDisplayName("pod")
			actor := wf.Status.Nodes.FindByDisplayName("actor")
			return pod != nil && pod.Phase == wfv1.NodeSucceeded && actor != nil && actor.Phase == wfv1.NodePending,
				"the pod step to succeed while the actor step is Pending"
		}), actorTimeout).
		WaitForWorkflow(fixtures.ToBeFailed, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			pod := status.Nodes.FindByDisplayName("pod")
			require.NotNil(t, pod)
			assert.Equal(t, wfv1.NodeSucceeded, pod.Phase)
			actor := status.Nodes.FindByDisplayName("actor")
			require.NotNil(t, actor)
			assert.Equal(t, wfv1.NodeFailed, actor.Phase)
			assert.Equal(t, "timeout", actor.Message)
			assert.Nil(t, actor.ActorTask, "the task was never handed to an actor")
		})
}

// TestVanishedActor checks that a running step whose actor goes away fails,
// and that the actor is not created again.
func (s *ActorsSuite) TestVanishedActor() {
	var name string
	s.Given().
		Workflow(`
metadata:
  generateName: actor-vanished-
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "sleep 600"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			ok := actorTaskOut(wf.Status.Nodes.FindByDisplayName(wf.Name)) && len(wf.Status.Actors) == 1
			if ok {
				name = wf.Status.Actors[0].Name
			}
			return ok, "the actor step to run"
		}), actorTimeout).
		And(func() {
			s.mustFakeControl("/delete-actor", map[string]string{"name": name})
		}).
		WaitForWorkflow(fixtures.ToBeCompleted, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, metadata *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			assert.NotEqual(t, wfv1.WorkflowSucceeded, status.Phase)
			n := status.Nodes.FindByDisplayName(metadata.Name)
			require.NotNil(t, n)
			assert.Equal(t, wfv1.NodeError, n.Phase)
			assert.Equal(t, `actor key "session" has run and is now missing; it is not created again`, n.Message)
			require.Len(t, status.Actors, 1, "the actor is not created again")
			assert.Equal(t, name, status.Actors[0].Name)
			assert.Equal(t, wfv1.ActorDeleted, status.Actors[0].State)
		})
}

// TestActorThroughApproval checks that a keyed actor keeps its files while
// the workflow waits at an approval.
func (s *ActorsSuite) TestActorThroughApproval() {
	var actor string
	s.Given().
		Workflow(`
metadata:
  generateName: actor-approval-
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: plan
        template: plan
    - - name: approve
        template: approve
    - - name: implement
        template: implement
    # A step's result is captured only when something refers to it.
    outputs:
      parameters:
      - name: implement
        valueFrom:
          parameter: "{{steps.implement.outputs.result}}"
  - name: approve
    suspend: {}
  - name: plan
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "mkdir -p /work && echo the-plan > /work/plan"]
  - name: implement
    actor:
      key: session
      command: [sh, -c, "cat /work/plan"]
`).
		When().
		SubmitWorkflow().
		// The workflow waits at approve until it is resumed, and meanwhile
		// its actor is suspended.
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			approve := wf.Status.Nodes.FindByDisplayName("approve")
			if approve == nil || approve.Phase != wfv1.NodeRunning {
				return false, "the approve step to wait"
			}
			for _, rec := range wf.Status.Actors {
				if rec.Key == "session" && rec.State == wfv1.ActorSuspended {
					actor = rec.Name
					return true, ""
				}
			}
			return false, "the session actor to be suspended while approve waits"
		}), actorTimeout).
		And(func() {
			state, ok := s.fakeActorState(actor)
			s.True(ok, "the actor exists in the actor runtime")
			s.Equal("ACTOR_STATE_SUSPENDED", state, "the actor runtime suspended the actor while approve waits")
		}).
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeResume}).
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			implement := status.Nodes.FindByDisplayName("implement")
			require.NotNil(t, implement)
			require.NotNil(t, implement.Outputs)
			require.NotNil(t, implement.Outputs.Result)
			assert.Equal(t, "the-plan", *implement.Outputs.Result)
			require.NotNil(t, implement.ActorTask)
			assert.Equal(t, actor, implement.ActorTask.ActorName, "implement resumes the suspended actor")
		})
}

// TestActorForkFanOut checks that forks of one key run at the same time,
// each see the source's files, and change nothing in the source.
func (s *ActorsSuite) TestActorForkFanOut() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-fork-
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: base
        template: base
      # Two tasks rather than withItems: the aggregated result of a
      # withItems task must be JSON, and a fork's result is plain text.
      - name: fork-1
        depends: base
        template: fork
        arguments:
          parameters:
          - name: index
            value: "1"
      - name: fork-2
        depends: base
        template: fork
        arguments:
          parameters:
          - name: index
            value: "2"
      - name: check
        depends: fork-1 && fork-2
        template: check
    # A step's result is captured only when something refers to it.
    outputs:
      parameters:
      - name: fork-1
        valueFrom:
          parameter: "{{tasks.fork-1.outputs.result}}"
      - name: fork-2
        valueFrom:
          parameter: "{{tasks.fork-2.outputs.result}}"
      - name: check
        valueFrom:
          parameter: "{{tasks.check.outputs.result}}"
  - name: base
    actor:
      key: base
      image: `+actorImage+`
      command: [sh, -c, "mkdir -p /work && echo base > /work/base"]
  - name: fork
    inputs:
      parameters:
      - name: index
    actor:
      forkFrom: base
      # Each fork prints, after the source's files, when it started and
      # ended its wait, in seconds, so the test can tell that they ran at
      # the same time.
      command: [sh, -c, "echo fork >> /work/base && echo fork > /work/fork-{{inputs.parameters.index}} && start=$(date +%s) && sleep 20 && cat /work/base && echo $start $(date +%s)"]
  - name: check
    actor:
      key: base
      command: [sh, -c, "cat /work/base; ls /work"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			type span struct{ start, end int64 }
			var spans []span
			for _, n := range status.Nodes {
				if n.Type == wfv1.NodeTypeActor && strings.HasPrefix(n.DisplayName, "fork-") {
					require.NotNil(t, n.Outputs)
					require.NotNil(t, n.Outputs.Result)
					files, times, ok := strings.Cut(*n.Outputs.Result, "\nfork\n")
					require.True(t, ok, "fork output %q", *n.Outputs.Result)
					assert.Equal(t, "base", files, "a fork sees the source's files")
					var sp span
					_, err := fmt.Sscanf(times, "%d %d", &sp.start, &sp.end)
					require.NoError(t, err, "fork times %q", times)
					spans = append(spans, sp)
				}
			}
			require.Len(t, spans, 2)
			assert.True(t, spans[0].start < spans[1].end && spans[1].start < spans[0].end,
				"the forks run at the same time, not one after the other: %v", spans)
			check := status.Nodes.FindByDisplayName("check")
			require.NotNil(t, check)
			require.NotNil(t, check.Outputs)
			require.NotNil(t, check.Outputs.Result)
			assert.Equal(t, "base\nbase", *check.Outputs.Result, "the forks changed nothing in the source")
		})
}

// TestActorRetryFromCheckpoint checks that a retried step restarts from
// the checkpoint taken before its first attempt.
func (s *ActorsSuite) TestActorRetryFromCheckpoint() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-retry-
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: setup
        template: setup
    - - name: work
        template: work
    # A step's result is captured only when something refers to it.
    outputs:
      parameters:
      - name: work
        valueFrom:
          parameter: "{{steps.work.outputs.result}}"
  - name: setup
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "mkdir -p /work && echo base > /work/base"]
  - name: work
    retryStrategy:
      limit: 1
      retryPolicy: Always
    actor:
      key: session
      command: [sh]
      source: |
        if [ "{{retries}}" = 0 ]; then
          echo dirty > /work/dirty
          exit 1
        fi
        test ! -e /work/dirty && cat /work/base
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			var attempts []wfv1.NodeStatus
			for _, n := range status.Nodes {
				if n.Type == wfv1.NodeTypeActor && strings.HasPrefix(n.DisplayName, "work(") {
					attempts = append(attempts, n)
				}
			}
			require.Len(t, attempts, 2)
			for _, n := range attempts {
				if n.Phase == wfv1.NodeSucceeded {
					require.NotNil(t, n.Outputs)
					require.NotNil(t, n.Outputs.Result)
					assert.Equal(t, "base", *n.Outputs.Result, "the retry started from the checkpoint")
				}
			}
		})
}

// TestActorArtifacts checks that an actor step gets its input artifact and
// saves its output artifact through pre-signed URLs to the artifact
// repository.
func (s *ActorsSuite) TestActorArtifacts() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-artifacts-
spec:
  entrypoint: main
  templates:
  - name: main
    outputs:
      parameters:
      - name: consumed
        valueFrom:
          parameter: "{{steps.consume.outputs.result}}"
    steps:
    - - name: produce
        template: produce
    - - name: consume
        template: consume
        arguments:
          artifacts:
          - name: in
            from: "{{steps.produce.outputs.artifacts.out}}"
  - name: produce
    actor:
      image: `+actorImage+`
      command: [sh, -c, "echo hello-artifact > /tmp/out.txt"]
    outputs:
      artifacts:
      - name: out
        path: /tmp/out.txt
  - name: consume
    inputs:
      artifacts:
      - name: in
        path: /tmp/in.txt
    actor:
      image: `+actorImage+`
      command: [sh, -c, "cat /tmp/in.txt"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			consume := status.Nodes.FindByDisplayName("consume")
			require.NotNil(t, consume)
			require.NotNil(t, consume.Outputs)
			require.NotNil(t, consume.Outputs.Result)
			assert.Equal(t, "hello-artifact", *consume.Outputs.Result)
		})
}

// TestActorRawInputArtifact checks that a raw input artifact, given as an
// argument or declared on the template, reaches the actor without an
// artifact store.
func (s *ActorsSuite) TestActorRawInputArtifact() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-raw-input-
spec:
  entrypoint: main
  templates:
  - name: main
    # A step's result is captured only if something reads it.
    outputs:
      parameters:
      - name: read
        valueFrom:
          parameter: "{{steps.read.outputs.result}}"
    steps:
    - - name: read
        template: read
        arguments:
          artifacts:
          - name: prompt
            raw:
              data: write a haiku
  - name: read
    inputs:
      artifacts:
      - name: prompt
        path: /tmp/prompt.txt
      - name: style
        path: /tmp/style.txt
        raw:
          data: terse
    actor:
      image: `+actorImage+`
      command: [sh]
      source: echo "$(cat /tmp/prompt.txt), $(cat /tmp/style.txt)"
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			read := status.Nodes.FindByDisplayName("read")
			require.NotNil(t, read)
			require.NotNil(t, read.Outputs)
			require.NotNil(t, read.Outputs.Result)
			assert.Equal(t, "write a haiku, terse", *read.Outputs.Result)
		})
}

// TestActorArchiveLogs checks that a failing actor step's stdout and
// stderr are archived, through a pre-signed URL, as its main-logs artifact,
// at the key a pod's log would have.
func (s *ActorsSuite) TestActorArchiveLogs() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-archive-logs-
spec:
  entrypoint: main
  templates:
  - name: main
    archiveLocation:
      archiveLogs: true
    actor:
      image: `+actorImage+`
      command: [sh, -c, "echo to-stdout; echo to-stderr >&2; exit 1"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeFailed, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, metadata *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			n := status.Nodes.FindByDisplayName(metadata.Name)
			require.NotNil(t, n)
			assert.Equal(t, wfv1.NodeFailed, n.Phase)
			assert.Equal(t, "main: Error (exit code 1)", n.Message)
			logs := n.Outputs.GetArtifactByName("main-logs")
			require.NotNil(t, logs, "the step's log was not archived")
			key, err := logs.GetKey()
			require.NoError(t, err)
			assert.True(t, strings.HasSuffix(key, "/main.log"), key)
			// Each stream's lines are in order, but not with the other's.
			assert.ElementsMatch(t, []string{"to-stdout", "to-stderr"}, strings.Fields(fixtures.ArtifactContent(t, "my-bucket", key)))
		})
}

// TestActorTimeout checks that a step that outlives its timeout fails, and
// that the workflow completes with its actor deleted.
func (s *ActorsSuite) TestActorTimeout() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-timeout-
spec:
  entrypoint: main
  templates:
  # activeDeadlineSeconds counts from when the step is offered to its
  # actor, not from the node's start, so a slow start of argo-agent or of
  # the actor doesn't use it up: a node still Pending at a timeout errors
  # instead of failing.
  - name: main
    activeDeadlineSeconds: 10
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "sleep 600"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeFailed, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, metadata *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			n := status.Nodes.FindByDisplayName(metadata.Name)
			require.NotNil(t, n)
			assert.Equal(t, wfv1.NodeFailed, n.Phase)
			assert.Equal(t, common.DeadlineExceededMessage, n.Message)
		}).
		When().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			return len(wf.Status.Actors) == 1 && wf.Status.Actors[0].State == wfv1.ActorDeleted, "the actor to be deleted"
		}), fixtures.WorkflowCompletionOkay(true), actorTimeout)
}

// TestActorStop checks that argo stop fails the running actor step at
// once, and that the exit handler runs in the same actor once the stopped
// step has let go of it, and finds the actor's files as the steps left
// them. The state is written by a step before the one that is stopped, so
// the stop need not wait for the stopped step to have written anything.
func (s *ActorsSuite) TestActorStop() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-stop-
spec:
  entrypoint: main
  onExit: exit
  templates:
  - name: main
    steps:
    - - name: prepare
        template: prepare
    - - name: work
        template: work
  - name: prepare
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "mkdir -p /work && echo before-stop > /work/state"]
  - name: work
    actor:
      key: session
      command: [sh, -c, "sleep 600"]
  # The exit handler reads the state in a step of its own, because a
  # step's result is captured only when something refers to it.
  - name: exit
    steps:
    - - name: read
        template: read
    outputs:
      parameters:
      - name: state
        valueFrom:
          parameter: "{{steps.read.outputs.result}}"
  - name: read
    actor:
      key: session
      command: [sh, -c, "cat /work/state"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			return actorTaskOut(wf.Status.Nodes.FindByDisplayName("work")), "the work step to run in its actor"
		}), actorTimeout).
		CreateWorkflowAction(wfv1.WorkflowActionSpec{Action: wfv1.ActionTypeStop}).
		WaitForWorkflow(fixtures.ToBeFailed, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, metadata *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			main := status.Nodes.FindByDisplayName(metadata.Name)
			require.NotNil(t, main)
			assert.Equal(t, wfv1.NodeFailed, main.Phase)
			work := status.Nodes.FindByDisplayName("work")
			require.NotNil(t, work)
			assert.Equal(t, wfv1.NodeFailed, work.Phase)
			exit := status.Nodes.FindByDisplayName(metadata.Name + ".onExit")
			require.NotNil(t, exit)
			assert.Equal(t, wfv1.NodeSucceeded, exit.Phase)
			read := status.Nodes.FindByDisplayName("read")
			require.NotNil(t, read)
			require.NotNil(t, read.ActorTask)
			require.NotNil(t, work.ActorTask)
			assert.Equal(t, work.ActorTask.ActorName, read.ActorTask.ActorName, "the exit handler runs in the stopped step's actor")
			require.NotNil(t, read.Outputs)
			require.NotNil(t, read.Outputs.Result)
			assert.Equal(t, "before-stop", *read.Outputs.Result)
		})
}

// TestActorCrash checks that a step whose actor crashes errors with the
// crash's reason.
func (s *ActorsSuite) TestActorCrash() {
	var name string
	s.Given().
		Workflow(`
metadata:
  generateName: actor-crash-
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "sleep 600"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			ok := actorTaskOut(wf.Status.Nodes.FindByDisplayName(wf.Name)) && len(wf.Status.Actors) == 1
			if ok {
				name = wf.Status.Actors[0].Name
			}
			return ok, "the actor step to run"
		}), actorTimeout).
		And(func() {
			s.mustFakeControl("/crash", map[string]string{"name": name, "reason": "out of memory"})
		}).
		WaitForWorkflow(fixtures.ToBeErrored, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, metadata *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			n := status.Nodes.FindByDisplayName(metadata.Name)
			require.NotNil(t, n)
			assert.Equal(t, wfv1.NodeError, n.Phase)
			assert.Equal(t, "actor crashed: out of memory", n.Message)
		})
}

// TestActorWorkerSelector checks that an actor runs on the workers that
// actors.substrate.workerSelector selects. The fake has no workers: it shows
// the actor the worker selector of its actor template.
func (s *ActorsSuite) TestActorWorkerSelector() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-worker-selector-
spec:
  entrypoint: main
  templates:
  - name: main
    # A step's result is captured only if something reads it.
    outputs:
      parameters:
      - name: selector
        valueFrom:
          parameter: "{{steps.read.outputs.result}}"
    steps:
    - - name: read
        template: read
  - name: read
    actor:
      image: `+actorImage+`
      command: [sh]
      source: cat /argo-actor/info/worker-selector
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			n := status.Nodes.FindByDisplayName("read")
			require.NotNil(t, n)
			require.NotNil(t, n.Outputs)
			require.NotNil(t, n.Outputs.Result)
			assert.Equal(t, "workload=argo-e2e", *n.Outputs.Result)
		})
}

// TestActorEgressDenied checks that an actor reaches no host that
// actors.substrate.egress does not list: the egress gateway refuses it.
func (s *ActorsSuite) TestActorEgressDenied() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-egress-denied-
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: fetch
        template: fetch
    # A step's result is captured only when something refers to it.
    outputs:
      parameters:
      - name: fetch
        valueFrom:
          parameter: "{{steps.fetch.outputs.result}}"
  # example.com is not in actors.substrate.egress, so the gateway refuses
  # the request without connecting to it.
  - name: fetch
    actor:
      image: `+actorImage+`
      command: [sh, -c, "if wget -q -O /dev/null http://example.com/ 2>/tmp/err; then echo reached; else cat /tmp/err; fi"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			fetch := status.Nodes.FindByDisplayName("fetch")
			require.NotNil(t, fetch)
			require.NotNil(t, fetch.Outputs)
			require.NotNil(t, fetch.Outputs.Result)
			assert.Contains(t, *fetch.Outputs.Result, "403", "the egress gateway refuses a host egress does not list")
		})
}

// TestActorWorkflowDeletedMidStep checks that a workflow deleted while an
// actor step runs is kept by the actors finalizer until its actor is
// deleted, and then goes.
func (s *ActorsSuite) TestActorWorkflowDeletedMidStep() {
	var actor string
	s.Given().
		Workflow(`
metadata:
  generateName: actor-deleted-
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: work
        template: work
  - name: work
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "sleep 600"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			work := wf.Status.Nodes.FindByDisplayName("work")
			if !actorTaskOut(work) {
				return false, "the work step to run in its actor"
			}
			actor = work.ActorTask.ActorName
			return slices.Contains(wf.Finalizers, common.FinalizerActors), "the actors finalizer"
		}), actorTimeout).
		DeleteWorkflow().
		// The finalizer waits for the stopped step to let go of its actor.
		WaitForWorkflowListCount(actorTimeout, 0).
		And(func() {
			_, ok := s.fakeActorState(actor)
			s.False(ok, "the workflow is gone only once its actor %s is deleted", actor)
		})
}

// TestActorRetain checks that under actorGC Retain a keyed actor is left
// suspended in the actor runtime when its workflow completes, and recorded
// as Released, while an actor without a key is deleted, and that the
// workflow's actors finalizer is removed once nothing is left to delete.
func (s *ActorsSuite) TestActorRetain() {
	var released string
	// Argo never deletes a released actor. Not a t.Cleanup: the test's
	// context, which the control call uses, is cancelled before those run.
	defer func() {
		if released != "" {
			_, err := s.fakeControl("/delete-actor", map[string]string{"name": released})
			s.NoError(err, "delete the released actor %s", released)
		}
	}()
	s.Given().
		Workflow(`
metadata:
  generateName: actor-retain-
spec:
  entrypoint: main
  actorGC:
    strategy: Retain
  templates:
  - name: main
    steps:
    - - name: keyed
        template: keyed
      - name: own
        template: own
  - name: keyed
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "mkdir -p /work && echo kept > /work/state"]
  - name: own
    actor:
      image: `+actorImage+`
      command: ["true"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		// The release and the finalizer's removal follow the completion.
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			ok := len(wf.Status.Actors) == 1 && wf.Status.Actors[0].State == wfv1.ActorReleased && !slices.Contains(wf.Finalizers, common.FinalizerActors)
			if ok {
				released = wf.Status.Actors[0].Name
			}
			return ok, "the keyed actor to be released and the actors finalizer removed"
		}), fixtures.WorkflowCompletionOkay(true), actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			require.Len(t, status.Actors, 1, "the record of the actor without a key is dropped once it is deleted")
			assert.Equal(t, "session", status.Actors[0].Key)
			state, ok := s.fakeActorState(released)
			assert.True(t, ok, "the released actor is left in the actor runtime")
			assert.Equal(t, "ACTOR_STATE_SUSPENDED", state, "the released actor is left suspended")

			keyed, own := status.Nodes.FindByDisplayName("keyed"), status.Nodes.FindByDisplayName("own")
			require.NotNil(t, keyed)
			require.NotNil(t, keyed.ActorTask)
			assert.Equal(t, released, keyed.ActorTask.ActorName)
			require.NotNil(t, own)
			require.NotNil(t, own.ActorTask)
			_, ok = s.fakeActorState(own.ActorTask.ActorName)
			assert.False(t, ok, "the actor without a key is deleted")
		})
}

// TestActorSizeLimit checks that a workflow whose actor template asks for
// more than actors.limits.max fails when the workflow controller first
// reconciles it, before any actor is created.
func (s *ActorsSuite) TestActorSizeLimit() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-size-limit-
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      image: `+actorImage+`
      command: ["true"]
      resources:
        limits:
          cpu: "4"
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeFailed, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			assert.Contains(t, status.Message, "templates.main.actor.resources.limits.cpu 4 exceeds the maximum actor size (actors.limits.max.cpu: 2)")
			assert.Empty(t, status.Actors, "no actor is created")
		})
}
