//go:build actors

package e2e

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/test/e2e/fixtures"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// ActorsSuite runs actor templates (`make test-actors`) on the fake Agent
// Substrate of the actors profile, which runs each actor as a pod. With
// E2E_SUBSTRATE_CONFIG set (`make test-actors-substrate`), it runs them on
// the real Agent Substrate that `make substrate-up` installed instead, and
// skips the tests that need the fake's controls.
type ActorsSuite struct {
	fixtures.E2ESuite
	// substrate is true when the suite runs on a real Agent Substrate.
	substrate bool
}

// actorImage is the image the tests' actors are created from.
const actorImage = "alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"

// actorTimeout bounds the wait for a workflow with actor steps: a new actor
// pulls its image, and a real Agent Substrate snapshots it first.
const actorTimeout = 3 * time.Minute

func (s *ActorsSuite) SetupSuite() {
	s.E2ESuite.SetupSuite()
	if path := os.Getenv("E2E_SUBSTRATE_CONFIG"); path != "" {
		s.substrate = true
		s.configureSubstrate(path)
	}
}

// configureSubstrate sets `actors` in the workflow controller's ConfigMap to
// the configuration `make substrate-up` wrote to path, with the executor
// image E2E_ACTOR_EXECUTOR_IMAGE names: Agent Substrate pulls it, so it must
// be pushed to a registry and pinned by digest.
func (s *ActorsSuite) configureSubstrate(path string) {
	t := s.T()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var file struct {
		Actors *config.ActorsConfig `json:"actors"`
	}
	require.NoError(t, yaml.UnmarshalStrict(data, &file), path)
	require.NotNil(t, file.Actors, "%s has no actors key", path)
	require.NotNil(t, file.Actors.Substrate, "%s has no actors.substrate", path)
	executor := os.Getenv("E2E_ACTOR_EXECUTOR_IMAGE")
	require.NotEmpty(t, executor, "E2E_ACTOR_EXECUTOR_IMAGE must name the argoexec image under test, pushed to a registry Agent Substrate can pull from and pinned by digest")
	file.Actors.Substrate.ExecutorImage = executor
	require.NoError(t, file.Actors.Validate())
	actors, err := yaml.Marshal(file.Actors)
	require.NoError(t, err)

	ctx := logging.TestContext(t.Context())
	configMaps := s.KubeClient.CoreV1().ConfigMaps(fixtures.Namespace)
	cm, err := configMaps.Get(ctx, common.ConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
	if cm.Data["actors"] == string(actors) {
		return
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data["actors"] = string(actors)
	_, err = configMaps.Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	s.waitForActors()
}

// waitForActors waits until the controller has applied the `actors` key: it
// applies a changed key without a restart, and says so only in its log, so
// it submits a one-step actor workflow until one is not failed for want of
// an actor runtime.
func (s *ActorsSuite) waitForActors() {
	t := s.T()
	ctx := logging.TestContext(t.Context())
	client, err := versioned.NewForConfig(s.RestConfig)
	require.NoError(t, err)
	workflows := client.ArgoprojV1alpha1().Workflows(fixtures.Namespace)
	probe := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "actor-probe-", Labels: map[string]string{fixtures.Label: "true"}},
		Spec: wfv1.WorkflowSpec{
			Entrypoint: "main",
			Templates: []wfv1.Template{{
				Name:  "main",
				Actor: &wfv1.ActorTemplate{Image: actorImage, Command: []string{"true"}},
			}},
		},
	}
	// Each probe may take up to actorTimeout; a failed probe is not retried
	// past it.
	deadline := time.Now().Add(actorTimeout)
	for {
		wf, err := workflows.Create(ctx, probe, metav1.CreateOptions{})
		require.NoError(t, err)
		var done *wfv1.Workflow
		for done == nil || !done.Status.Phase.Completed() {
			require.True(t, time.Now().Before(deadline), "the probe workflow %s did not complete", wf.Name)
			time.Sleep(time.Second)
			done, err = workflows.Get(ctx, wf.Name, metav1.GetOptions{})
			require.NoError(t, err)
		}
		if done.Status.Phase == wfv1.WorkflowSucceeded {
			return
		}
		n := done.Status.Nodes.FindByDisplayName(done.Name)
		require.NotNil(t, n, "the probe workflow %s has no node: %s", done.Name, done.Status.Message)
		require.Contains(t, n.Message, "actor templates are not available", "the probe workflow %s failed", done.Name)
		require.True(t, time.Now().Before(deadline), "the workflow controller did not apply the actors configuration")
	}
}

// requireFake skips a test that needs the fake Agent Substrate's controls.
func (s *ActorsSuite) requireFake() {
	if s.substrate {
		s.T().Skip("needs the controls of the fake Agent Substrate")
	}
}

// fakeControl calls one of the fake Agent Substrate's test controls
// (test/e2e/fakesubstrate) through the API server's service proxy.
func (s *ActorsSuite) fakeControl(path string, params map[string]string) {
	t := s.T()
	t.Helper()
	ctx := logging.TestContext(t.Context())
	_, err := s.KubeClient.CoreV1().Services(fixtures.Namespace).ProxyGet("http", "fake-substrate", "8081", path, params).DoRaw(ctx)
	require.NoError(t, err, "fake Agent Substrate control %s", path)
}

// setUnavailable makes the fake's control API answer every call
// Unavailable, or answer again.
func (s *ActorsSuite) setUnavailable(unavailable bool) {
	value := "false"
	if unavailable {
		value = "true"
	}
	s.fakeControl("/unavailable", map[string]string{"value": value})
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
	s.requireFake()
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
	s.requireFake()
	var atespace, name string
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
			n := wf.Status.Nodes.FindByDisplayName(wf.Name)
			ok := n != nil && n.Phase == wfv1.NodeRunning && n.ActorTask != nil && len(wf.Status.Actors) == 1
			if ok {
				atespace, name = wf.Status.Actors[0].Scope, wf.Status.Actors[0].Name
			}
			return ok, "the actor step to run"
		}), actorTimeout).
		And(func() {
			s.fakeControl("/delete-actor", map[string]string{"atespace": atespace, "name": name})
		}).
		WaitForWorkflow(fixtures.ToBeCompleted, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, metadata *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			assert.NotEqual(t, wfv1.WorkflowSucceeded, status.Phase)
			n := status.Nodes.FindByDisplayName(metadata.Name)
			require.NotNil(t, n)
			assert.Equal(t, wfv1.NodeError, n.Phase)
			assert.True(t, strings.HasSuffix(n.Message, "has run and is now missing; it is not created again"), n.Message)
			assert.Len(t, status.Actors, 1, "the actor is not created again")
		})
}

// TestActorThroughApproval checks that a keyed actor keeps its files while
// the workflow waits at an approval.
func (s *ActorsSuite) TestActorThroughApproval() {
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
    suspend:
      duration: "5"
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
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			implement := status.Nodes.FindByDisplayName("implement")
			require.NotNil(t, implement)
			require.NotNil(t, implement.Outputs)
			require.NotNil(t, implement.Outputs.Result)
			assert.Equal(t, "the-plan", *implement.Outputs.Result)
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
      command: [sh, -c, "echo fork >> /work/base && echo fork > /work/fork-{{inputs.parameters.index}} && cat /work/base"]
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
			forks := 0
			for _, n := range status.Nodes {
				if n.Type == wfv1.NodeTypeActor && strings.HasPrefix(n.DisplayName, "fork-") {
					forks++
					require.NotNil(t, n.Outputs)
					require.NotNil(t, n.Outputs.Result)
					assert.Equal(t, "base\nfork", *n.Outputs.Result, "a fork sees the source's files")
				}
			}
			assert.Equal(t, 2, forks)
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
  # The timeout counts from the node's start, and a node still pending at
  # its deadline errors instead of failing, so leave time for argo-agent.
  - name: main
    timeout: 30s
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
			assert.NotEmpty(t, n.Message)
		}).
		When().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			return len(wf.Status.Actors) == 1 && wf.Status.Actors[0].State == wfv1.ActorDeleted, "the actor to be deleted"
		}), fixtures.WorkflowCompletionOkay(true), actorTimeout)
}

// TestActorStop checks that argo stop fails the running actor step at
// once, and that the exit handler runs in the same actor once the stopped
// step has let go of it.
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
    actor:
      key: session
      image: `+actorImage+`
      command: [sh, -c, "mkdir -p /work && echo before-stop > /work/state && sleep 600"]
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
			n := wf.Status.Nodes.FindByDisplayName(wf.Name)
			return n != nil && n.Phase == wfv1.NodeRunning && n.ActorTask != nil, "the actor step to run"
		}), actorTimeout).
		Wait(5*time.Second).
		ShutdownWorkflow(wfv1.ShutdownStrategyStop).
		WaitForWorkflow(fixtures.ToBeFailed, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, metadata *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			main := status.Nodes.FindByDisplayName(metadata.Name)
			require.NotNil(t, main)
			assert.Equal(t, wfv1.NodeFailed, main.Phase)
			exit := status.Nodes.FindByDisplayName(metadata.Name + ".onExit")
			require.NotNil(t, exit)
			assert.Equal(t, wfv1.NodeSucceeded, exit.Phase)
			read := status.Nodes.FindByDisplayName("read")
			require.NotNil(t, read)
			require.NotNil(t, read.Outputs)
			require.NotNil(t, read.Outputs.Result)
			assert.Equal(t, "before-stop", *read.Outputs.Result)
		})
}

// TestActorCrash checks that a step whose actor crashes errors with the
// crash's reason.
func (s *ActorsSuite) TestActorCrash() {
	s.requireFake()
	var atespace, name string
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
			n := wf.Status.Nodes.FindByDisplayName(wf.Name)
			ok := n != nil && n.Phase == wfv1.NodeRunning && n.ActorTask != nil && len(wf.Status.Actors) == 1
			if ok {
				atespace, name = wf.Status.Actors[0].Scope, wf.Status.Actors[0].Name
			}
			return ok, "the actor step to run"
		}), actorTimeout).
		And(func() {
			s.fakeControl("/crash", map[string]string{"atespace": atespace, "name": name, "reason": "out of memory"})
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

func TestActorsSuite(t *testing.T) {
	suite.Run(t, new(ActorsSuite))
}

// TestActorPool checks that an actor runs on the namespace's worker
// selector, or on the worker pool its template's actor-pool annotation
// names.
func (s *ActorsSuite) TestActorPool() {
	s.requireFake()
	s.Given().
		Workflow(`
metadata:
  generateName: actor-pool-
spec:
  entrypoint: main
  templates:
  - name: main
    # A step's result is captured only if something reads it.
    outputs:
      parameters:
      - name: default
        valueFrom:
          parameter: "{{steps.default.outputs.result}}"
      - name: large
        valueFrom:
          parameter: "{{steps.large.outputs.result}}"
    steps:
    - - name: default
        template: default
      - name: large
        template: large
  - name: default
    actor:
      image: `+actorImage+`
      command: [sh]
      source: cat /argo-actor/info/worker-selector
  - name: large
    annotations:
      workflows.argoproj.io/actor-pool: large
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
			for name, want := range map[string]string{"default": "workload=argo-e2e", "large": "size=large,workload=argo-e2e"} {
				n := status.Nodes.FindByDisplayName(name)
				require.NotNil(t, n, name)
				require.NotNil(t, n.Outputs, name)
				require.NotNil(t, n.Outputs.Result, name)
				assert.Equal(t, want, *n.Outputs.Result, name)
			}
		})
}

// TestActorPoolRefused checks that a workflow naming a worker pool that is
// not configured is refused when it is submitted.
func (s *ActorsSuite) TestActorPoolRefused() {
	s.requireFake()
	s.Given().
		Workflow(`
metadata:
  generateName: actor-pool-refused-
  annotations:
    workflows.argoproj.io/actor-pool: gpu
spec:
  entrypoint: main
  templates:
  - name: main
    actor:
      image: `+actorImage+`
      command: ["true"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeFailed, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			assert.Contains(t, status.Message, `worker pool "gpu"`)
		})
}
