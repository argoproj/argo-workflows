package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argofake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/tracing"
)

// TestResourceAgent runs a task set through the resource agent: the
// resource task creates its object and claims it, the informer sees the
// claimed object meet its success condition, and the result with its
// output parameters reaches the task set's status. The HTTP task in the
// same set is not the resource agent's.
func TestResourceAgent(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "foos"}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "FooList"})
	created := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.com/v1",
		"kind":       "Foo",
		"metadata":   map[string]any{"name": "my-foo", "namespace": "my-ns"},
		"status":     map[string]any{"phase": "Done"},
	}}
	staging := t.TempDir()
	kubectlRunnerFn = func(ctx context.Context, args ...string) ([]byte, error) {
		require.Equal(t, "create", args[1])
		require.Contains(t, args, filepath.Join(staging, "res", "manifest.yaml"))
		obj, err := dynamicClient.Resource(gvr).Namespace("my-ns").Create(ctx, created, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		return json.Marshal(obj)
	}
	t.Cleanup(func() { kubectlRunnerFn = runKubectl })

	taskSet := &wfv1.WorkflowTaskSet{
		ObjectMeta: metav1.ObjectMeta{Name: "my-wf", Namespace: "my-ns"},
		Spec: wfv1.WorkflowTaskSetSpec{Tasks: map[string]wfv1.Template{
			"res": {
				Resource: &wfv1.ResourceTemplate{
					Action:           "create",
					Manifest:         "apiVersion: example.com/v1\nkind: Foo\nmetadata:\n  name: my-foo\n",
					SuccessCondition: "status.phase == Done",
				},
				Outputs: wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "phase", ValueFrom: &wfv1.ValueFrom{JSONPath: "{.status.phase}"}}}},
			},
			"http": {HTTP: &wfv1.HTTP{URL: "http://example.com"}},
		}},
	}
	wfClient := argofake.NewClientset(taskSet)
	watcher := watch.NewFake()
	wfClient.PrependWatchReactor("workflowtasksets", k8stesting.DefaultWatchReactor(watcher, nil))

	tr, err := tracing.New(ctx, `argoexec`)
	require.NoError(t, err)
	process := &Process{
		Namespace:  "my-ns",
		Tracing:    tr,
		newRuntime: func(TaskPaths) ContainerRuntimeExecutor { return nil },
	}
	re := NewResourceAgentExecutor(process, TaskPaths{Staging: staging}, wfClient, dynamicClient, "my-wf", "my-uid", 2, 10*time.Millisecond)
	done := make(chan error, 1)
	go func() { done <- re.Run(ctx) }()

	// The same tasks twice: each runs once.
	watcher.Add(taskSet.DeepCopy())
	watcher.Modify(taskSet.DeepCopy())

	taskSets := wfClient.ArgoprojV1alpha1().WorkflowTaskSets("my-ns")
	var nodes map[string]wfv1.NodeResult
	require.Eventually(t, func() bool {
		got, getErr := taskSets.Get(ctx, "my-wf", metav1.GetOptions{})
		require.NoError(t, getErr)
		nodes = got.Status.Nodes
		return nodes["res"].Phase == wfv1.NodeSucceeded
	}, 10*time.Second, 10*time.Millisecond)
	require.Never(t, func() bool {
		got, getErr := taskSets.Get(ctx, "my-wf", metav1.GetOptions{})
		require.NoError(t, getErr)
		return got.Status.Nodes["res"].Phase != wfv1.NodeSucceeded
	}, 500*time.Millisecond, 10*time.Millisecond, "a late Running report replaced the result")
	require.NotNil(t, nodes["res"].Outputs)
	require.Eventually(t, func() bool {
		left, readErr := os.ReadDir(staging)
		return readErr == nil && len(left) == 0
	}, 10*time.Second, 10*time.Millisecond, "the task's directory is removed")
	assert.Equal(t, "Done", nodes["res"].Outputs.Parameters[0].Value.String())
	assert.NotContains(t, nodes, "http")

	obj, err := dynamicClient.Resource(gvr).Namespace("my-ns").Get(ctx, "my-foo", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "true", obj.GetLabels()[common.LabelKeyAgentResourcePrefix+"my-uid"])

	completed := taskSet.DeepCopy()
	completed.Labels = map[string]string{common.LabelKeyCompleted: "true"}
	watcher.Modify(completed)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the resource agent did not stop when the workflow completed")
	}
}

func TestResourceWatch_NodesShareAResource(t *testing.T) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "foos"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "FooList"})
	_, err := client.Resource(gvr).Namespace("my-ns").Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.com/v1",
		"kind":       "Foo",
		"metadata":   map[string]any{"name": "shared", "namespace": "my-ns"},
		"status":     map[string]any{"phase": "Done"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	key := resourceKey{informerKey: informerKey{gvr: gvr, namespace: "my-ns"}, name: "shared"}
	tmpl := &wfv1.Template{Resource: &wfv1.ResourceTemplate{Action: "get", SuccessCondition: "status.phase == Done"}}

	first := newResourceWatch(client, "uid-1")
	first.stop = ctx.Done()
	results := make(chan map[string]wfv1.NodeResult, 2)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case seen := <-first.outputs:
				if got := first.evaluate(ctx, seen); len(got) > 0 {
					results <- got
				}
			}
		}
	}()
	succeeded := map[string]bool{}
	require.NoError(t, first.claim(ctx, key))
	// The resource is labelled already, so the API server sends no event for the later nodes' claims: they aren't made here.
	for _, together := range [][]string{{"a"}, {"later"}, {"c", "d", "e"}} {
		for _, nodeID := range together {
			require.NoError(t, first.expect(nodeID, key, tmpl))
		}
		require.NoError(t, first.watch(ctx, key))
		for !containsAll(succeeded, together) {
			select {
			case got := <-results:
				for id, result := range got {
					succeeded[id] = result.Phase == wfv1.NodeSucceeded
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("nodes %v have no result", together)
			}
		}
	}
	assert.Equal(t, map[string]bool{"a": true, "later": true, "c": true, "d": true, "e": true}, succeeded)

	second := newResourceWatch(client, "uid-2")
	require.NoError(t, second.claim(ctx, key))
	obj, err := client.Resource(gvr).Namespace("my-ns").Get(ctx, "shared", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "true", obj.GetLabels()[first.labelKey()], "another workflow's claim keeps this workflow's label")
	assert.Equal(t, "true", obj.GetLabels()[second.labelKey()])
}

func containsAll(have map[string]bool, keys []string) bool {
	for _, key := range keys {
		if _, ok := have[key]; !ok {
			return false
		}
	}
	return true
}

func TestResourceWatch_UnwatchableTypeDoesNotBlockOthers(t *testing.T) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	foos := informerKey{gvr: schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "foos"}, namespace: "my-ns"}
	bars := informerKey{gvr: schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "bars"}, namespace: "my-ns"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{foos.gvr: "FooList", bars.gvr: "BarList"})
	client.PrependReactor("list", "bars", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	w := newResourceWatch(client, "uid")
	w.stop = ctx.Done()

	go func() { _, _ = w.ensure(ctx, bars) }()
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		_, registered := w.informers[bars]
		return registered
	}, 10*time.Second, 10*time.Millisecond)

	watched := make(chan error, 1)
	go func() {
		_, err := w.ensure(ctx, foos)
		watched <- err
	}()
	select {
	case err := <-watched:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a type that cannot be listed blocked the watch of another type")
	}
}

// Many tasks at once, some of which fail: each acts on its own manifest,
// keeps its own result, and leaves no files behind.
func TestResourceAgent_ManyTasksAtOnce(t *testing.T) {
	logs := logging.NewTestHook()
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Info, logging.Text, logs))
	gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "foos"}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "FooList"})
	kubectlRunnerFn = func(ctx context.Context, args ...string) ([]byte, error) {
		manifest, err := os.ReadFile(args[slices.Index(args, "-f")+1])
		if err != nil {
			return nil, err
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(manifest, &obj.Object); err != nil {
			return nil, err
		}
		created, err := dynamicClient.Resource(gvr).Namespace("my-ns").Create(ctx, obj, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		return json.Marshal(created)
	}
	t.Cleanup(func() { kubectlRunnerFn = runKubectl })

	const tasks = 40
	broken := func(i int) bool { return i%10 == 9 }
	taskSet := &wfv1.WorkflowTaskSet{
		ObjectMeta: metav1.ObjectMeta{Name: "my-wf", Namespace: "my-ns"},
		Spec:       wfv1.WorkflowTaskSetSpec{Tasks: map[string]wfv1.Template{}},
	}
	for i := range tasks {
		manifest := fmt.Sprintf("apiVersion: example.com/v1\nkind: Foo\nmetadata:\n  name: foo-%02d\n", i)
		if broken(i) {
			manifest = "kind: [unclosed"
		}
		taskSet.Spec.Tasks[fmt.Sprintf("n%02d", i)] = wfv1.Template{
			Resource: &wfv1.ResourceTemplate{Action: "create", Manifest: manifest},
			Outputs:  wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "name", ValueFrom: &wfv1.ValueFrom{JSONPath: "{.metadata.name}"}}}},
		}
	}
	wfClient := argofake.NewClientset(taskSet)
	watcher := watch.NewFake()
	wfClient.PrependWatchReactor("workflowtasksets", k8stesting.DefaultWatchReactor(watcher, nil))

	tr, err := tracing.New(ctx, `argoexec`)
	require.NoError(t, err)
	process := &Process{
		Namespace:  "my-ns",
		Tracing:    tr,
		newRuntime: func(TaskPaths) ContainerRuntimeExecutor { return nil },
	}
	staging := t.TempDir()
	// Results that cross within one patch interval must not replace each other.
	re := NewResourceAgentExecutor(process, TaskPaths{Staging: staging}, wfClient, dynamicClient, "my-wf", "my-uid", 8, 200*time.Millisecond)
	// The fake client drops what changes between an informer's list and its watch, which an API server replays: the watch is open before the tasks run.
	re.watch.stop = ctx.Done()
	_, err = re.watch.ensure(ctx, informerKey{gvr: gvr, namespace: "my-ns"})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(dynamicClient.Actions(), func(action k8stesting.Action) bool { return action.GetVerb() == "watch" })
	}, 10*time.Second, 10*time.Millisecond)
	go func() { _ = re.Run(ctx) }()
	watcher.Add(taskSet.DeepCopy())

	taskSets := wfClient.ArgoprojV1alpha1().WorkflowTaskSets("my-ns")
	status := func() map[string]wfv1.NodeResult {
		got, getErr := taskSets.Get(ctx, "my-wf", metav1.GetOptions{})
		require.NoError(t, getErr)
		return got.Status.Nodes
	}
	unfulfilled := func() []string {
		nodes := status()
		var ids []string
		for i := range tasks {
			id := fmt.Sprintf("n%02d", i)
			if !nodes[id].Phase.Fulfilled(nil) {
				ids = append(ids, fmt.Sprintf("%s=%q", id, nodes[id].Phase))
			}
		}
		return ids
	}
	if !assert.Eventually(t, func() bool { return len(unfulfilled()) == 0 }, 15*time.Second, 20*time.Millisecond) {
		t.Fatalf("nodes without a result: %v", unfulfilled())
	}
	require.Never(t, func() bool { return len(unfulfilled()) > 0 }, time.Second, 20*time.Millisecond, "a fulfilled node went back to Running")

	nodes := status()
	for i := range tasks {
		node := nodes[fmt.Sprintf("n%02d", i)]
		if broken(i) {
			assert.Equal(t, wfv1.NodeError, node.Phase, "n%02d", i)
			continue
		}
		require.Equal(t, wfv1.NodeSucceeded, node.Phase, "n%02d: %s", i, node.Message)
		assert.Equal(t, fmt.Sprintf("foo-%02d", i), node.Outputs.Parameters[0].Value.String(), "n%02d has another task's resource", i)
	}
	require.Eventually(t, func() bool {
		left, readErr := os.ReadDir(staging)
		return readErr == nil && len(left) == 0
	}, 10*time.Second, 10*time.Millisecond, "every task's directory is removed, failed tasks' too")
	for _, entry := range logs.AllEntries() {
		assert.NotEqual(t, "incorrect trace parentage", entry.Msg, "%v", entry.Fields)
	}
}

// Nodes of two workflows wait on one resource while it changes: each node
// gets one result, whenever it started waiting.
func TestResourceWatch_SharedResourceUnderLoad(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "foos"}
	key := resourceKey{informerKey: informerKey{gvr: gvr, namespace: "my-ns"}, name: "shared"}
	tmpl := &wfv1.Template{Resource: &wfv1.ResourceTemplate{Action: "get", SuccessCondition: "status.phase == Done", FailureCondition: "status.phase == Broken"}}
	const nodesPerWorkflow = 20

	for name, tc := range map[string]struct {
		change func(ctx context.Context, foos dynamicResource) error
		want   wfv1.NodePhase
	}{
		"Succeeds": {want: wfv1.NodeSucceeded, change: func(ctx context.Context, foos dynamicResource) error {
			_, err := foos.Patch(ctx, "shared", types.MergePatchType, []byte(`{"status":{"phase":"Done"}}`), metav1.PatchOptions{})
			return err
		}},
		"Fails": {want: wfv1.NodeFailed, change: func(ctx context.Context, foos dynamicResource) error {
			_, err := foos.Patch(ctx, "shared", types.MergePatchType, []byte(`{"status":{"phase":"Broken"}}`), metav1.PatchOptions{})
			return err
		}},
		"Deleted": {want: wfv1.NodeFailed, change: func(ctx context.Context, foos dynamicResource) error {
			return foos.Delete(ctx, "shared", metav1.DeleteOptions{})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
			defer cancel()
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "FooList"})
			foos := client.Resource(gvr).Namespace("my-ns")
			_, err := foos.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "example.com/v1",
				"kind":       "Foo",
				"metadata":   map[string]any{"name": "shared", "namespace": "my-ns"},
				"status":     map[string]any{"phase": "Pending"},
			}}, metav1.CreateOptions{})
			require.NoError(t, err)

			var mu sync.Mutex
			results := map[string][]wfv1.NodePhase{}
			var waiting sync.WaitGroup
			var failures atomic.Int32
			for _, uid := range []string{"uid-1", "uid-2"} {
				w := newResourceWatch(client, uid)
				w.stop = ctx.Done()
				go func() {
					for {
						select {
						case <-ctx.Done():
							return
						case seen := <-w.outputs:
							for nodeID, result := range w.evaluate(ctx, seen) {
								mu.Lock()
								results[uid+"/"+nodeID] = append(results[uid+"/"+nodeID], result.Phase)
								mu.Unlock()
							}
						}
					}
				}()
				for i := range nodesPerWorkflow {
					waiting.Go(func() {
						// Half of the nodes start waiting only after the resource changed.
						if i%2 == 1 {
							time.Sleep(50 * time.Millisecond)
						}
						nodeID := fmt.Sprintf("n%02d", i)
						if w.expect(nodeID, key, tmpl) != nil || w.claim(ctx, key) != nil || w.watch(ctx, key) != nil {
							failures.Add(1)
						}
					})
				}
			}
			time.Sleep(25 * time.Millisecond)
			require.NoError(t, tc.change(ctx, foos))
			waiting.Wait()

			if name == "Deleted" {
				// A node that claims a resource that is gone fails its task; the others must be told.
				mu.Lock()
				defer mu.Unlock()
				for id, phases := range results {
					assert.Equal(t, []wfv1.NodePhase{tc.want}, phases, id)
				}
				return
			}
			require.Zero(t, failures.Load())
			resultCount := func() int {
				mu.Lock()
				defer mu.Unlock()
				return len(results)
			}
			require.Eventually(t, func() bool { return resultCount() == 2*nodesPerWorkflow }, 10*time.Second, 10*time.Millisecond)
			time.Sleep(200 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			for id, phases := range results {
				assert.Equal(t, []wfv1.NodePhase{tc.want}, phases, id)
			}
		})
	}
}

func TestResourceWatch_OneInformerPerType(t *testing.T) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	key := informerKey{gvr: schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "foos"}, namespace: "my-ns"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{key.gvr: "FooList"})
	w := newResourceWatch(client, "uid")
	w.stop = ctx.Done()

	var failures atomic.Int32
	var ensuring sync.WaitGroup
	for range 50 {
		ensuring.Go(func() {
			if _, err := w.ensure(ctx, key); err != nil {
				failures.Add(1)
			}
		})
	}
	ensuring.Wait()
	require.Zero(t, failures.Load())
	assert.Len(t, w.informers, 1)
	lists := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "list" {
			lists++
		}
	}
	assert.Equal(t, 1, lists)
}

// A result stays pending until a patch succeeds, however the earlier
// patches failed.
func TestPatchTaskSetStatus_KeepsResultsUntilPatched(t *testing.T) {
	original := taskSetPatchBackoff
	taskSetPatchBackoff = wait.Backoff{Duration: time.Millisecond, Steps: 3}
	t.Cleanup(func() { taskSetPatchBackoff = original })

	for name, tc := range map[string]struct {
		err      error
		failures int32
		want     wfv1.NodePhase
	}{
		// More failures than one patch's retries: the result waits for the next interval.
		"TransientErrors": {err: apierr.NewServerTimeout(schema.GroupResource{Resource: "workflowtasksets"}, "patch", 1), failures: 4, want: wfv1.NodeSucceeded},
		"PermanentError":  {err: apierr.NewBadRequest("bad patch"), failures: 1, want: wfv1.NodeError},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
			defer cancel()
			wfClient := argofake.NewClientset(&wfv1.WorkflowTaskSet{ObjectMeta: metav1.ObjectMeta{Name: "my-wf", Namespace: "my-ns"}})
			var patches atomic.Int32
			wfClient.PrependReactor("patch", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
				if patches.Add(1) <= tc.failures {
					return true, nil, tc.err
				}
				return false, nil, nil
			})
			taskSets := wfClient.ArgoprojV1alpha1().WorkflowTaskSets("my-ns")
			responses := make(chan response)
			go patchTaskSetStatus(ctx, taskSets, "my-wf", responses, 10*time.Millisecond)
			responses <- response{NodeID: "first", Result: &wfv1.NodeResult{Phase: wfv1.NodeSucceeded}}
			responses <- response{NodeID: "second", Result: &wfv1.NodeResult{Phase: wfv1.NodeSucceeded}}

			require.Eventually(t, func() bool {
				got, err := taskSets.Get(ctx, "my-wf", metav1.GetOptions{})
				require.NoError(t, err)
				return got.Status.Nodes["first"].Phase == tc.want && got.Status.Nodes["second"].Phase == tc.want
			}, 10*time.Second, 10*time.Millisecond)
			assert.Greater(t, patches.Load(), tc.failures)
		})
	}
}

// kubectl runs in this process through process-wide state, so each of
// many calls at once must still get its own outcome.
func TestRunKubectl_CallsAtOnceKeepTheirOwnOutcome(t *testing.T) {
	t.Setenv("KUBECONFIG", os.DevNull)
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Info, logging.Text))
	var wrong atomic.Int32
	var calls sync.WaitGroup
	for i := range 60 {
		calls.Go(func() {
			if i%2 == 0 {
				out, err := runKubectl(ctx, "kubectl", "version", "--client", "-o", "json")
				if err != nil || !bytes.Contains(out, []byte("clientVersion")) {
					wrong.Add(1)
				}
				return
			}
			if _, err := runKubectl(ctx, "kubectl", "create", "-f", "/nonexistent/manifest.yaml", "-o", "json"); err == nil {
				wrong.Add(1)
			}
		})
	}
	calls.Wait()
	assert.Zero(t, wrong.Load(), "calls that got another call's outcome")
}

type dynamicResource = interface {
	Patch(ctx context.Context, name string, pt types.PatchType, data []byte, options metav1.PatchOptions, subresources ...string) (*unstructured.Unstructured, error)
	Delete(ctx context.Context, name string, options metav1.DeleteOptions, subresources ...string) error
}
