//go:build actors

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/test/e2e/fixtures"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// The tests in this file run only on a real Agent Substrate
// (`make test-actors-substrate`): they need what the fake does not give,
// process snapshots, workers that can be killed, and the real egress
// gateway. They port the actor demos (an agent that keeps its memory across
// an approval, forks of an agent, and a worker that dies under an agent),
// with a stub agent in place of a model, so they need no network and answer
// the same every time.

// agentImage is the image the demo actors are created from: it has Python
// for the stub agent.
const agentImage = "python:3.13-alpine@sha256:b47659d21a60135f52f162f9a9234784dcef99bdbaf6cd57c8486bfd0eddb29d"

// stubAgent is the stub agent. `agent start` starts it as a process of its
// own, which keeps everything it is told in memory and nowhere else;
// `agent tell <text>` tells it something, and `agent recall` prints, as
// JSON, its process ID and everything it was told. Later steps talk to the
// same process, so what it recalls is there only because the process
// survived.
const stubAgent = `#!/usr/bin/env python3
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

// installAgent is a script that installs the stub agent as `agent` and
// starts it, quietly.
func installAgent() string {
	return "cat > /usr/local/bin/agent <<'AGENT'\n" + stubAgent + "AGENT\nchmod +x /usr/local/bin/agent\nagent start > /dev/null\n"
}

// indent indents every line of s by n spaces, for a YAML block scalar.
func indent(s string, n int) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pad + l
		}
	}
	return strings.Join(lines, "\n")
}

// agentMemory is what `agent recall` prints.
type agentMemory struct {
	PID  int      `json:"pid"`
	Told []string `json:"told"`
}

// lastJSON decodes the last line of a node's result as JSON into out.
func lastJSON(t *testing.T, n *wfv1.NodeStatus, out any) {
	t.Helper()
	require.NotNil(t, n)
	require.NotNil(t, n.Outputs, "node %s has no outputs: %s", n.DisplayName, n.Message)
	require.NotNil(t, n.Outputs.Result, "node %s has no result", n.DisplayName)
	lines := strings.Split(strings.TrimSpace(*n.Outputs.Result), "\n")
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), out), "node %s: %s", n.DisplayName, *n.Outputs.Result)
}

// requireSubstrate skips a test that needs a real Agent Substrate.
func (s *ActorsSuite) requireSubstrate() {
	if !s.substrate {
		s.T().Skip("needs a real Agent Substrate (make test-actors-substrate)")
	}
}

// kate runs Agent Substrate's kubectl plugin, which `make substrate-up`
// builds next to the configuration it writes, as the installer's bootstrap
// owner.
func (s *ActorsSuite) kate(args ...string) (string, error) {
	bin := filepath.Join(filepath.Dir(os.Getenv("E2E_SUBSTRATE_CONFIG")), "bin", "kubectl-ate")
	// Cleanups call it too, after the test's context is canceled.
	out, err := exec.CommandContext(context.WithoutCancel(s.T().Context()), bin, args...).CombinedOutput()
	return string(out), err
}

// actorWorker returns the namespace and name of the worker pod the actor
// runs on, as `kubectl ate get actors` reports it, or "" while it has none.
func (s *ActorsSuite) actorWorker(atespace, actor string) (string, string) {
	out, err := s.kate("get", "actors", "-a", atespace)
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

// eventually polls the named workflow until done returns true. Unlike
// WaitForWorkflow, which re-checks only when the workflow changes and stops
// once it has completed, it can wait for time to pass and for a change after
// the workflow completed.
func (s *ActorsSuite) eventually(name, message string, done func(*wfv1.Workflow) bool) {
	workflows := versioned.NewForConfigOrDie(s.RestConfig).ArgoprojV1alpha1().Workflows(fixtures.Namespace)
	// The condition runs on another goroutine, where a failed require
	// would not end the test: it returns false instead.
	var getErr error
	ok := s.Eventually(func() bool {
		var wf *wfv1.Workflow
		wf, getErr = workflows.Get(s.T().Context(), name, metav1.GetOptions{})
		return getErr == nil && done(wf)
	}, actorTimeout, time.Second, message)
	s.Require().True(ok, "last error getting the workflow: %v", getErr)
}

// actorState returns the actor's state as `kubectl ate get actors`
// reports it, without its ACTOR_STATE_ prefix, for example SUSPENDED.
func (s *ActorsSuite) actorState(atespace, actor string) string {
	out, err := s.kate("get", "actors", "-a", atespace)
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

// TestActorDemoMemory ports demo 1: an agent keeps its memory across an
// approval, during which its actor is suspended, and under actorGC Retain
// its actor is left suspended in Agent Substrate when the workflow ends.
func (s *ActorsSuite) TestActorDemoMemory() {
	s.requireSubstrate()
	var name, atespace, actor string
	s.T().Cleanup(func() {
		if actor != "" {
			out, err := s.kate("delete", "actor", actor, "-a", atespace)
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
      image: `+agentImage+`
      command: [sh]
      source: |
`+indent(installAgent(), 8)+`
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
				name, atespace, actor = wf.Name, wf.Status.Actors[0].Scope, wf.Status.Actors[0].Name
			}
			return ok, "the actor to be suspended during the approval"
		}), actorTimeout).
		And(func() {
			s.Equal("SUSPENDED", s.actorState(atespace, actor), "the actor is suspended in Agent Substrate during the approval")
		}).
		WaitForWorkflow(fixtures.ToBeSucceeded, actorTimeout).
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
			lastJSON(t, status.Nodes.FindByDisplayName("investigate"), &investigate)
			lastJSON(t, status.Nodes.FindByDisplayName("fix"), &fix)
			assert.Equal(t, []string{"bug: add() subtracts b from a"}, investigate.Told)
			assert.Equal(t, investigate.PID, fix.PID, "the same agent process answers after the approval")
			assert.Equal(t, []string{"bug: add() subtracts b from a", "approved: give the fix"}, fix.Told, "the agent remembers the investigation")
			assert.Equal(t, "SUSPENDED", s.actorState(atespace, actor), "the released actor is left suspended in Agent Substrate")
		})
}

// TestActorDemoFork ports demo 2: three forks of an agent each see the
// original's memory and files, and the original is unchanged afterwards.
func (s *ActorsSuite) TestActorDemoFork() {
	s.requireSubstrate()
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
      image: `+agentImage+`
      command: [sh]
      source: |
`+indent(installAgent(), 8)+`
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
		WaitForWorkflow(fixtures.ToBeSucceeded, 2*actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			const original = "def parse_duration(text): return int(text[:-1])"
			var setup agentMemory
			lastJSON(t, status.Nodes.FindByDisplayName("setup"), &setup)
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
				lastJSON(t, &n, &attempt)
				approaches[attempt.Approach] = true
				assert.Equal(t, setup.PID, attempt.Before.PID, "%s: the fork runs a copy of the original agent process", attempt.Approach)
				assert.Equal(t, studied, attempt.Before.Told, "%s: the fork remembers what the original was told", attempt.Approach)
				assert.Equal(t, original, attempt.FileBefore, "%s: the fork has the original's files", attempt.Approach)
				assert.Equal(t, append(studied, "fixed it: "+attempt.Approach), attempt.After.Told)
			}
			assert.Equal(t, map[string]bool{"shortest": true, "fastest": true, "most-forgiving": true}, approaches)
			var review struct {
				Memory agentMemory `json:"memory"`
				File   string      `json:"file"`
				Files  []string    `json:"files"`
			}
			lastJSON(t, status.Nodes.FindByDisplayName("review"), &review)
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
func (s *ActorsSuite) TestActorDemoCrash() {
	s.requireSubstrate()
	var name, atespace, actor string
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
      image: `+agentImage+`
      command: [sh]
      source: |
`+indent(installAgent(), 8)+`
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
				name, atespace, actor = wf.Name, wf.Status.Actors[0].Scope, wf.Status.Actors[0].Name
			}
			return ok, "the first attempt of migrate to run"
		}), actorTimeout).
		And(func() {
			// Give the attempt time to tell the agent and leave its marker
			// file: it then sleeps.
			s.eventually(name, "the first attempt of migrate to run for 15s", func(wf *wfv1.Workflow) bool {
				n := wf.Status.Nodes.FindByDisplayName("migrate(0)")
				return n != nil && n.Phase == wfv1.NodeRunning && time.Since(n.StartedAt.Time) > 15*time.Second
			})
			t := s.T()
			ns, pod := s.actorWorker(atespace, actor)
			require.NotEmpty(t, pod, "the actor %s has no worker", actor)
			ctx := logging.TestContext(t.Context())
			zero := int64(0)
			require.NoError(t, s.KubeClient.CoreV1().Pods(ns).Delete(ctx, pod, metav1.DeleteOptions{GracePeriodSeconds: &zero}))
		}).
		WaitForWorkflow(fixtures.ToBeSucceeded, 2*actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			var investigate agentMemory
			lastJSON(t, status.Nodes.FindByDisplayName("investigate"), &investigate)
			first := status.Nodes.FindByDisplayName("migrate(0)")
			require.NotNil(t, first)
			assert.Equal(t, wfv1.NodeError, first.Phase, "the attempt whose worker died")
			assert.Contains(t, first.Message, "actor crashed")
			var retry struct {
				Attempt int         `json:"attempt"`
				Before  agentMemory `json:"before"`
				Disk    []string    `json:"disk"`
			}
			lastJSON(t, status.Nodes.FindByDisplayName("migrate(1)"), &retry)
			assert.Equal(t, 1, retry.Attempt)
			assert.Equal(t, investigate.PID, retry.Before.PID, "the retry talks to the agent process as checkpointed")
			assert.Equal(t, investigate.Told, retry.Before.Told, "the agent remembers the investigation, and nothing of the attempt that died")
			assert.Empty(t, retry.Disk, "no file of the attempt that died is left")
		})
}

// TestActorEgressCredential checks that the egress gateway puts the
// credential of an actors.substrate.egress rule in the header a request
// carries with a placeholder, so the credential never enters the actor. It
// calls a public echo service, E2E_ACTOR_EGRESS_ECHO_HOST (default
// postman-echo.com), so the cluster needs internet access; it runs in the
// nightly real Agent Substrate job.
func (s *ActorsSuite) TestActorEgressCredential() {
	s.requireSubstrate()
	t := s.T()
	host := os.Getenv("E2E_ACTOR_EGRESS_ECHO_HOST")
	if host == "" {
		host = "postman-echo.com"
	}
	// The cleanups below run after the test's context is canceled.
	ctx := logging.TestContext(context.WithoutCancel(t.Context()))
	const secret, credential = "actor-egress-echo", "e2e-credential-7f3a"
	secrets := s.KubeClient.CoreV1().Secrets(fixtures.Namespace)
	_ = secrets.Delete(ctx, secret, metav1.DeleteOptions{})
	_, err := secrets.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secret, Labels: map[string]string{fixtures.Label: "true"}},
		StringData: map[string]string{"token": credential},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = secrets.Delete(ctx, secret, metav1.DeleteOptions{}) })
	s.setEgress([]config.SubstrateEgressRule{{
		Host:       host,
		Credential: &config.SubstrateEgressCredential{Prefix: "Bearer ", SecretKeyRef: config.SubstrateSecretKeyRef{Name: secret, Key: "token"}},
	}})
	t.Cleanup(func() { s.setEgress(nil) })

	s.Given().
		Workflow(`
metadata:
  generateName: actor-egress-
spec:
  entrypoint: main
  templates:
  # The result of a step is kept only when its parent refers to it.
  - name: main
    dag:
      tasks:
      - name: call
        template: call
    outputs:
      parameters:
      - name: authorization
        valueFrom:
          parameter: "{{tasks.call.outputs.result}}"
  - name: call
    actor:
      image: `+agentImage+`
      command: [python3]
      source: |
        import json, urllib.request
        # The gateway replaces the header only if the request carries it. The
        # echo service's CDN refuses Python's default User-Agent.
        req = urllib.request.Request("https://`+host+`/headers", headers={"Authorization": "Bearer placeholder", "User-Agent": "argo-workflows-e2e"})
        with urllib.request.urlopen(req, timeout=30) as resp:
            headers = json.load(resp)["headers"]
        print(json.dumps({"authorization": headers.get("authorization", "")}))
`).
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeCompleted, actorTimeout).
		Then().
		ExpectWorkflow(func(t *testing.T, _ *metav1.ObjectMeta, status *wfv1.WorkflowStatus) {
			n := status.Nodes.FindByDisplayName("call")
			require.NotNil(t, n)
			require.Equal(t, wfv1.NodeSucceeded, n.Phase, "the actor could not reach %s: %s", host, n.Message)
			var got struct {
				Authorization string `json:"authorization"`
			}
			lastJSON(t, n, &got)
			assert.Equal(t, "Bearer "+credential, got.Authorization, "the gateway put the credential in the header")
		})
}

// setEgress sets actors.substrate.egress in the workflow controller's
// ConfigMap and waits for the controller to apply it, which it says only in
// its log.
func (s *ActorsSuite) setEgress(rules []config.SubstrateEgressRule) {
	t := s.T()
	// The test's cleanup calls it after the test's context is canceled.
	ctx := logging.TestContext(context.WithoutCancel(t.Context()))
	configMaps := s.KubeClient.CoreV1().ConfigMaps(fixtures.Namespace)
	cm, err := configMaps.Get(ctx, common.ConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
	var actors config.ActorsConfig
	require.NoError(t, yaml.UnmarshalStrict([]byte(cm.Data["actors"]), &actors))
	require.NotNil(t, actors.Substrate)
	actors.Substrate.Egress = rules
	data, err := yaml.Marshal(&actors)
	require.NoError(t, err)
	if cm.Data["actors"] == string(data) {
		return
	}
	cm.Data["actors"] = string(data)
	_, err = configMaps.Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	// The controller says it applied the change only in its log.
	time.Sleep(15 * time.Second)
	s.waitForActors()
}
