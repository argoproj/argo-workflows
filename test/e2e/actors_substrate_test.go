//go:build substrate

package e2e

import (
	"context"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/test/e2e/fixtures"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// SubstrateSuite runs actor templates on the real Agent Substrate of the
// actors-substrate profile (`make test-substrate`; see "Running The Actor
// Tests Against Agent Substrate" in docs/running-locally.md). Its tests need
// what a fake can't give: process snapshots, workers that can be killed, and
// the real egress gateway. Only the nightly Actors Substrate E2E workflow
// runs them; no required CI job builds with the substrate tag.
//
// The demo tests port the actor demos (an agent that keeps its memory across
// an approval, forks of an agent, and a worker that dies under an agent),
// with a stub agent in place of a model, so they need no network and answer
// the same every time.
type SubstrateSuite struct {
	fixtures.E2ESuite
}

func TestSubstrateSuite(t *testing.T) {
	suite.Run(t, new(SubstrateSuite))
}

// substrateTimeout bounds the wait for a workflow with actor steps: a new
// actor pulls its image, and Agent Substrate snapshots it first.
const substrateTimeout = 3 * time.Minute

// substrateAlpineImage is the image of the tests' plain actors.
const substrateAlpineImage = "alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"

// substrateAgentImage is the image the demo actors are created from: it has
// Python for the stub agent.
const substrateAgentImage = "python:3.13-alpine@sha256:b47659d21a60135f52f162f9a9234784dcef99bdbaf6cd57c8486bfd0eddb29d"

// stubAgentScript is the stub agent. `agent start` starts it as a process of
// its own, which keeps everything it is told in memory and nowhere else;
// `agent tell <text>` tells it something, and `agent recall` prints, as
// JSON, its process ID and everything it was told. Later steps talk to the
// same process, so what it recalls is there only because the process
// survived.
const stubAgentScript = `#!/usr/bin/env python3
import json, os, subprocess, sys, time, urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer

PORT = 7070

def call(path, text=""):
    req = urllib.request.Request("http://127.0.0.1:%d/%s" % (PORT, path), data=text.encode(), method="POST")
    with urllib.request.urlopen(req, timeout=10) as resp:
        return resp.read().decode()

def serve():
    memory = {"pid": os.getpid(), "told": []}
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass
        def do_POST(self):
            text = self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode()
            if self.path == "/tell":
                memory["told"].append(text)
                reply = "noted %d" % len(memory["told"])
            elif self.path == "/recall":
                reply = json.dumps(memory, sort_keys=True)
            else:
                self.send_response(404)
                self.end_headers()
                return
            body = reply.encode()
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
    HTTPServer(("127.0.0.1", PORT), Handler).serve_forever()

cmd = sys.argv[1]
if cmd == "serve":
    serve()
elif cmd == "start":
    subprocess.Popen([sys.executable, os.path.abspath(__file__), "serve"], stdin=subprocess.DEVNULL,
                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
    for _ in range(100):
        try:
            call("recall")
            break
        except OSError:
            time.sleep(0.1)
    print(call("recall"))
elif cmd == "tell":
    print(call("tell", sys.argv[2]))
elif cmd == "recall":
    print(call("recall"))
`

// installStubAgent returns a script that installs the stub agent as `agent`
// and starts it, quietly, indented by 8 spaces for the YAML block scalar of
// an actor's source.
func installStubAgent() string {
	script := "cat > /usr/local/bin/agent <<'AGENT'\n" + stubAgentScript + "AGENT\nchmod +x /usr/local/bin/agent\nagent start > /dev/null\n"
	lines := strings.Split(strings.TrimRight(script, "\n"), "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = "        " + l
		}
	}
	return strings.Join(lines, "\n")
}

// agentMemory is what `agent recall` prints.
type agentMemory struct {
	PID  int      `json:"pid"`
	Told []string `json:"told"`
}

// resultJSON decodes the last line of a node's result as JSON into out.
func resultJSON(t *testing.T, n *wfv1.NodeStatus, out any) {
	t.Helper()
	require.NotNil(t, n)
	require.NotNil(t, n.Outputs, "node %s has no outputs: %s", n.DisplayName, n.Message)
	require.NotNil(t, n.Outputs.Result, "node %s has no result", n.DisplayName)
	lines := strings.Split(strings.TrimSpace(*n.Outputs.Result), "\n")
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), out), "node %s: %s", n.DisplayName, *n.Outputs.Result)
}

// kate runs Agent Substrate's kubectl plugin, which `make substrate-up`
// installs, as the installer's bootstrap owner, in the atespace of the
// tests' namespace.
func (s *SubstrateSuite) kate(args ...string) (string, error) {
	args = append(append([]string{"ate"}, args...), "-a", fixtures.Namespace)
	// Cleanups call it too, after the test's context is canceled.
	out, err := exec.CommandContext(context.WithoutCancel(s.T().Context()), "kubectl", args...).CombinedOutput()
	return string(out), err
}

// actorWorker returns the namespace and name of the worker pod the actor
// runs on, as `kubectl ate get actors` reports it, or "" while it has none.
func (s *SubstrateSuite) actorWorker(actor string) (string, string) {
	out, err := s.kate("get", "actors")
	s.Require().NoError(err, out)
	// The table is aligned: the worker pod starts under its column's header.
	// Other columns, such as TEMPLATE, also hold a slash.
	column := -1
	for line := range strings.SplitSeq(out, "\n") {
		if i := strings.Index(line, "WORKER POD"); i >= 0 {
			column = i
			continue
		}
		if column < 0 || len(line) <= column || !strings.Contains(line, actor) {
			continue
		}
		if f := strings.Fields(line[column:]); len(f) > 0 {
			if ns, pod, ok := strings.Cut(f[0], "/"); ok && ns != "" && pod != "" {
				return ns, pod
			}
		}
	}
	return "", ""
}

// actorState returns the actor's state as `kubectl ate get actors`
// reports it, without its ACTOR_STATE_ prefix, for example SUSPENDED.
func (s *SubstrateSuite) actorState(actor string) string {
	out, err := s.kate("get", "actors")
	s.Require().NoError(err, out)
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.Contains(line, actor) {
			continue
		}
		for f := range strings.FieldsSeq(line) {
			switch f = strings.TrimPrefix(f, "ACTOR_STATE_"); f {
			case "RUNNING", "SUSPENDED", "SUSPENDING", "RESUMING", "CRASHED", "CREATING", "REVERTING":
				return f
			}
		}
	}
	return ""
}

// eventually polls the named workflow until done returns true. Unlike
// WaitForWorkflow, which re-checks only when the workflow changes and stops
// once it has completed, it can wait for time to pass and for a change after
// the workflow completed.
func (s *SubstrateSuite) eventually(name, message string, done func(*wfv1.Workflow) bool) {
	workflows := versioned.NewForConfigOrDie(s.RestConfig).ArgoprojV1alpha1().Workflows(fixtures.Namespace)
	// The condition runs on another goroutine, where a failed require
	// would not end the test: it returns false instead.
	var getErr error
	ok := s.Eventually(func() bool {
		var wf *wfv1.Workflow
		wf, getErr = workflows.Get(s.T().Context(), name, metav1.GetOptions{})
		return getErr == nil && done(wf)
	}, substrateTimeout, time.Second, message)
	s.Require().True(ok, "last error getting the workflow: %v", getErr)
}

// TestSubstrateArtifacts checks that actors reach the artifact repository
// through Agent Substrate's egress gateway: one step saves an output
// artifact and the next gets it as an input, both through pre-signed URLs.
func (s *SubstrateSuite) TestSubstrateArtifacts() {
	s.Given().
		Workflow(`
metadata:
  generateName: substrate-artifacts-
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
      image: `+substrateAlpineImage+`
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
      image: `+substrateAlpineImage+`
      command: [sh, -c, "cat /tmp/in.txt"]
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, substrateTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			consume := status.Nodes.FindByDisplayName("consume")
			require.NotNil(t, consume)
			require.NotNil(t, consume.Outputs)
			require.NotNil(t, consume.Outputs.Result)
			assert.Equal(t, "hello-artifact", *consume.Outputs.Result)
		})
}

// TestActorDemoMemory ports demo 1: an agent keeps its memory across an
// approval, during which its actor is suspended, and under actorGC Retain
// its actor is left suspended in Agent Substrate when the workflow ends.
func (s *SubstrateSuite) TestActorDemoMemory() {
	var name, actor string
	s.T().Cleanup(func() {
		if actor != "" {
			out, err := s.kate("delete", "actor", actor)
			s.NoError(err, "delete the released actor: %s", out)
		}
	})
	s.Given().
		Workflow(`
metadata:
  generateName: actor-demo-memory-
spec:
  entrypoint: main
  actorGC:
    strategy: Retain
  templates:
  - name: main
    outputs:
      parameters:
      - {name: investigate, valueFrom: {parameter: "{{tasks.investigate.outputs.result}}"}}
      - {name: fix, valueFrom: {parameter: "{{tasks.fix.outputs.result}}"}}
    dag:
      tasks:
      - {name: investigate, template: investigate}
      - {name: approve, template: approve, depends: investigate}
      - {name: fix, template: fix, depends: approve}
  - name: approve
    suspend:
      duration: "20"
  - name: investigate
    actor:
      key: session
      image: `+substrateAgentImage+`
      command: [sh]
      source: |
`+installStubAgent()+`
        agent tell 'bug: add() subtracts b from a' > /dev/null
        agent recall
  - name: fix
    actor:
      key: session
      command: [sh]
      source: |
        agent tell 'approved: give the fix' > /dev/null
        agent recall
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			approve := wf.Status.Nodes.FindByDisplayName("approve")
			ok := approve != nil && approve.Phase == wfv1.NodeRunning && len(wf.Status.Actors) == 1 && wf.Status.Actors[0].State == wfv1.ActorSuspended
			if ok {
				name, actor = wf.Name, wf.Status.Actors[0].Name
			}
			return ok, "the actor to be suspended during the approval"
		}), substrateTimeout).
		And(func() {
			s.Equal("SUSPENDED", s.actorState(actor), "the actor is suspended in Agent Substrate during the approval")
		}).
		WaitForWorkflow(fixtures.ToBeSucceeded, substrateTimeout).
		And(func() {
			// The release and the finalizer's removal follow the completion.
			s.eventually(name, "the actor to be released and the actors finalizer removed", func(wf *wfv1.Workflow) bool {
				return len(wf.Status.Actors) == 1 && wf.Status.Actors[0].State == wfv1.ActorReleased && !slices.Contains(wf.Finalizers, common.FinalizerActors)
			})
		}).
		Then().
		ExpectWorkflow(func(t *testing.T, metadata *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			assert.NotContains(t, metadata.Finalizers, common.FinalizerActors, "a released actor does not hold the workflow")
			var investigate, fix agentMemory
			resultJSON(t, status.Nodes.FindByDisplayName("investigate"), &investigate)
			resultJSON(t, status.Nodes.FindByDisplayName("fix"), &fix)
			assert.Equal(t, []string{"bug: add() subtracts b from a"}, investigate.Told)
			assert.Equal(t, investigate.PID, fix.PID, "the same agent process answers after the approval")
			assert.Equal(t, []string{"bug: add() subtracts b from a", "approved: give the fix"}, fix.Told, "the agent remembers the investigation")
			assert.Equal(t, "SUSPENDED", s.actorState(actor), "the released actor is left suspended in Agent Substrate")
		})
}

// TestActorDemoFork ports demo 2: three forks of an agent each see the
// original's memory and files, and the original is unchanged afterwards.
func (s *SubstrateSuite) TestActorDemoFork() {
	s.Given().
		Workflow(`
metadata:
  generateName: actor-demo-fork-
spec:
  entrypoint: main
  templates:
  - name: main
    outputs:
      parameters:
      - {name: setup, valueFrom: {parameter: "{{tasks.setup.outputs.result}}"}}
      - {name: review, valueFrom: {parameter: "{{tasks.review.outputs.result}}"}}
      - {name: attempts, valueFrom: {parameter: "{{tasks.attempt.outputs.result}}"}}
    dag:
      tasks:
      - {name: setup, template: setup}
      - name: attempt
        template: attempt
        depends: setup
        arguments:
          parameters: [{name: approach, value: "{{item}}"}]
        withItems: [shortest, fastest, most-forgiving]
      - {name: review, template: review, depends: attempt}
  - name: setup
    actor:
      key: repo
      image: `+substrateAgentImage+`
      command: [sh]
      source: |
`+installStubAgent()+`
        mkdir -p /repo
        echo 'def parse_duration(text): return int(text[:-1])' > /repo/duration.py
        agent tell 'studied duration.py: it fails on 1h30m' > /dev/null
        agent recall
  - name: attempt
    inputs:
      parameters: [{name: approach}]
    actor:
      forkFrom: repo
      command: [sh]
      source: |
        before=$(agent recall)
        file_before=$(cat /repo/duration.py)
        echo '# fixed: {{inputs.parameters.approach}}' >> /repo/duration.py
        agent tell 'fixed it: {{inputs.parameters.approach}}' > /dev/null
        python3 -c 'import json, sys; print(json.dumps({"approach": sys.argv[1], "before": json.loads(sys.argv[2]), "fileBefore": sys.argv[3], "after": json.loads(sys.argv[4])}))' \
          '{{inputs.parameters.approach}}' "$before" "$file_before" "$(agent recall)"
  - name: review
    actor:
      key: repo
      command: [sh]
      source: |
        python3 -c 'import json, sys; print(json.dumps({"memory": json.loads(sys.argv[1]), "file": open("/repo/duration.py").read().strip(), "files": sorted(__import__("os").listdir("/repo"))}))' "$(agent recall)"
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded, 2*substrateTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			const original = "def parse_duration(text): return int(text[:-1])"
			var setup agentMemory
			resultJSON(t, status.Nodes.FindByDisplayName("setup"), &setup)
			studied := []string{"studied duration.py: it fails on 1h30m"}
			assert.Equal(t, studied, setup.Told)
			approaches := map[string]bool{}
			for _, n := range status.Nodes {
				if n.Type != wfv1.NodeTypeActor || !strings.HasPrefix(n.DisplayName, "attempt(") {
					continue
				}
				var attempt struct {
					Approach   string      `json:"approach"`
					Before     agentMemory `json:"before"`
					FileBefore string      `json:"fileBefore"`
					After      agentMemory `json:"after"`
				}
				resultJSON(t, &n, &attempt)
				approaches[attempt.Approach] = true
				assert.Equal(t, setup.PID, attempt.Before.PID, "%s: the fork runs a copy of the original agent process", attempt.Approach)
				assert.Equal(t, studied, attempt.Before.Told, "%s: the fork remembers what the original was told", attempt.Approach)
				assert.Equal(t, original, attempt.FileBefore, "%s: the fork has the original's files", attempt.Approach)
				assert.Equal(t, append(slices.Clone(studied), "fixed it: "+attempt.Approach), attempt.After.Told)
			}
			assert.Equal(t, map[string]bool{"shortest": true, "fastest": true, "most-forgiving": true}, approaches)
			var review struct {
				Memory agentMemory `json:"memory"`
				File   string      `json:"file"`
				Files  []string    `json:"files"`
			}
			resultJSON(t, status.Nodes.FindByDisplayName("review"), &review)
			assert.Equal(t, setup.PID, review.Memory.PID)
			assert.Equal(t, studied, review.Memory.Told, "no fork changed the original's memory")
			assert.Equal(t, original, review.File, "no fork changed the original's files")
			assert.Equal(t, []string{"duration.py"}, review.Files)
		})
}

// TestActorDemoCrash ports demo 3: the worker an agent runs on is killed
// during a retried step; the retry starts from the checkpoint taken before
// the step, so the agent still remembers its investigation, and nothing of
// the attempt that died is left in its memory or on disk.
func (s *SubstrateSuite) TestActorDemoCrash() {
	var name, actor string
	s.Given().
		Workflow(`
metadata:
  generateName: actor-demo-crash-
spec:
  entrypoint: main
  templates:
  - name: main
    outputs:
      parameters:
      - {name: investigate, valueFrom: {parameter: "{{tasks.investigate.outputs.result}}"}}
      - {name: migrate, valueFrom: {parameter: "{{tasks.migrate.outputs.result}}"}}
    dag:
      tasks:
      - {name: investigate, template: investigate}
      - {name: migrate, template: migrate, depends: investigate}
  - name: investigate
    actor:
      key: session
      image: `+substrateAgentImage+`
      command: [sh]
      source: |
`+installStubAgent()+`
        mkdir -p /work
        agent tell 'conclusion: strip the USD suffix and map empty values to NULL before the cast' > /dev/null
        agent recall
  - name: migrate
    # A crash is an error, which is retried only with this policy.
    retryStrategy: {limit: 2, retryPolicy: Always}
    actor:
      key: session
      command: [sh]
      source: |
        before=$(agent recall)
        disk=$(ls /work | tr '\n' ' ')
        agent tell 'begin the migration (attempt {{retries}})' > /dev/null
        touch /work/migration-begun-by-attempt-{{retries}}
        # Tells the test that the attempt has left its traces.
        echo 1/2 > "$ARGO_PROGRESS_FILE"
        if [ "{{retries}}" = 0 ]; then
          echo "migrating: kill the worker now"
          sleep 300
        fi
        python3 -c 'import json, sys; print(json.dumps({"attempt": int(sys.argv[1]), "before": json.loads(sys.argv[2]), "disk": sys.argv[3].split()}))' '{{retries}}' "$before" "$disk"
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.Condition(func(wf *wfv1.Workflow) (bool, string) {
			n := wf.Status.Nodes.FindByDisplayName("migrate(0)")
			ok := n != nil && n.Phase == wfv1.NodeRunning && n.ActorTask != nil && len(wf.Status.Actors) == 1
			if ok {
				name, actor = wf.Name, wf.Status.Actors[0].Name
			}
			return ok, "the first attempt of migrate to run"
		}), substrateTimeout).
		And(func() {
			// Kill the worker only once the attempt has told the agent and
			// left its marker file, which it reports as progress, so the
			// retry's assertions see what a revert removes.
			s.eventually(name, "the first attempt of migrate to report that it left its traces", func(wf *wfv1.Workflow) bool {
				n := wf.Status.Nodes.FindByDisplayName("migrate(0)")
				return n != nil && n.Phase == wfv1.NodeRunning && n.Progress == "1/2"
			})
			t := s.T()
			ns, pod := s.actorWorker(actor)
			require.NotEmpty(t, pod, "the actor %s has no worker", actor)
			ctx := logging.TestContext(t.Context())
			zero := int64(0)
			require.NoError(t, s.KubeClient.CoreV1().Pods(ns).Delete(ctx, pod, metav1.DeleteOptions{GracePeriodSeconds: &zero}))
		}).
		WaitForWorkflow(fixtures.ToBeSucceeded, 2*substrateTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			var investigate agentMemory
			resultJSON(t, status.Nodes.FindByDisplayName("investigate"), &investigate)
			first := status.Nodes.FindByDisplayName("migrate(0)")
			require.NotNil(t, first)
			assert.Equal(t, wfv1.NodeError, first.Phase, "the attempt whose worker died")
			assert.Contains(t, first.Message, "actor crashed")
			var retry struct {
				Attempt int         `json:"attempt"`
				Before  agentMemory `json:"before"`
				Disk    []string    `json:"disk"`
			}
			resultJSON(t, status.Nodes.FindByDisplayName("migrate(1)"), &retry)
			assert.Equal(t, 1, retry.Attempt)
			assert.Equal(t, investigate.PID, retry.Before.PID, "the retry talks to the agent process as checkpointed")
			assert.Equal(t, investigate.Told, retry.Before.Told, "the agent remembers the investigation, and nothing of the attempt that died")
			assert.Empty(t, retry.Disk, "no file of the attempt that died is left")
		})
}
