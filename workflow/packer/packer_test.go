package packer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/file"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestDefault(t *testing.T) {
	assert.Equal(t, 1024*1024, getMaxWorkflowSize())
}

func TestDecompressWorkflow(t *testing.T) {
	cleanup := SetMaxWorkflowSize(230)
	defer cleanup()
	ctx := logging.TestContext(t.Context())

	t.Run("SmallWorkflow", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Status: wfv1.WorkflowStatus{
				Nodes: wfv1.Nodes{"foo": wfv1.NodeStatus{}},
			},
		}
		err := CompressWorkflowIfNeeded(ctx, wf)
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.NotEmpty(t, wf.Status.Nodes)
		assert.Empty(t, wf.Status.CompressedNodes)

		err = DecompressWorkflow(ctx, wf)
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.NotEmpty(t, wf.Status.Nodes)
		assert.Empty(t, wf.Status.CompressedNodes)
	})
	for name, algorithm := range map[string]string{
		"LargeWorkflow":       "",
		"LargeWorkflowZstd":   file.ZStdAlgorithm,
		"LargeWorkflowBrotli": file.BrotliAlgorithm,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(file.CompressionAlgorithmEnvVarKey, algorithm)
			wf := &wfv1.Workflow{
				Status: wfv1.WorkflowStatus{
					Nodes: wfv1.Nodes{"foo": wfv1.NodeStatus{}, "bar": wfv1.NodeStatus{}},
				},
			}
			err := CompressWorkflowIfNeeded(ctx, wf)
			require.NoError(t, err)
			assert.NotNil(t, wf)
			assert.Empty(t, wf.Status.Nodes)
			assert.NotEmpty(t, wf.Status.CompressedNodes)

			err = DecompressWorkflow(ctx, wf)
			require.NoError(t, err)
			assert.NotNil(t, wf)
			assert.NotEmpty(t, wf.Status.Nodes)
			assert.Empty(t, wf.Status.CompressedNodes)
		})
	}
	t.Run("TooLargeToCompressWorkflow", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{Entrypoint: "main"},
			Status: wfv1.WorkflowStatus{
				Nodes: wfv1.Nodes{"foo": wfv1.NodeStatus{}, "bar": wfv1.NodeStatus{}, "baz": wfv1.NodeStatus{}, "qux": wfv1.NodeStatus{}},
			},
		}
		err := CompressWorkflowIfNeeded(ctx, wf)
		require.Error(t, err)
		assert.True(t, IsTooLargeError(err))
		// if too large, we want the original back please
		assert.NotNil(t, wf)
		assert.NotEmpty(t, wf.Status.Nodes)
		assert.Empty(t, wf.Status.CompressedNodes)
	})
}

// sizeFixtures are workflows whose JSON size jsonSize must count exactly.
func sizeFixtures(t *testing.T) map[string]*wfv1.Workflow {
	t.Helper()
	started := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC))
	fixtures := map[string]*wfv1.Workflow{
		"Empty": {},
		"EmptyFields": {
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}, Annotations: map[string]string{}},
			Spec: wfv1.WorkflowSpec{
				Templates: []wfv1.Template{},
				Arguments: wfv1.Arguments{Parameters: []wfv1.Parameter{}},
			},
			Status: wfv1.WorkflowStatus{
				Nodes: wfv1.Nodes{"empty": wfv1.NodeStatus{Children: []string{}, Inputs: &wfv1.Inputs{}}},
			},
		},
		"Strings": {
			ObjectMeta: metav1.ObjectMeta{
				Name:        "héllo-世界",
				Annotations: map[string]string{"html": "<script>alert('&')</script>", "emoji": "🎉", "separators": "  "},
			},
			Status: wfv1.WorkflowStatus{
				Message: "control \x00\t\n\"\\ and invalid utf-8 \xff\xfe",
				Nodes: wfv1.Nodes{"n": wfv1.NodeStatus{
					ID:      "n",
					Message: "<b>a & b</b> 世界 🎉  ",
					Inputs:  &wfv1.Inputs{Parameters: []wfv1.Parameter{{Name: "p", Value: wfv1.AnyStringPtr("<&> \xff")}}},
				}},
			},
		},
		"RawJSON": {
			Spec: wfv1.WorkflowSpec{Templates: []wfv1.Template{{
				Name: "main",
				Steps: []wfv1.ParallelSteps{{Steps: []wfv1.WorkflowStep{{
					Name: "a",
					WithItems: []wfv1.Item{
						{Value: json.RawMessage(` { "html" : "<b>&</b>" , "n" : 1.50 , "list" : [ 1 , 2 ] } `)},
						{Value: json.RawMessage(`"plain"`)},
						{Value: json.RawMessage(`1e3`)},
					},
				}}}},
			}}},
		},
		"Times": {
			ObjectMeta: metav1.ObjectMeta{CreationTimestamp: started},
			Status: wfv1.WorkflowStatus{
				StartedAt: started,
				Nodes: wfv1.Nodes{
					"started":     wfv1.NodeStatus{ID: "started", StartedAt: started, FinishedAt: started},
					"not-started": wfv1.NodeStatus{ID: "not-started"},
				},
			},
		},
		"Generated": benchWorkflow(50, 4096),
	}
	paths, err := filepath.Glob("../../examples/*.yaml")
	require.NoError(t, err)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		if !strings.Contains(string(data), "\nkind: Workflow\n") || strings.Contains(string(data), "\n---") {
			continue
		}
		wf := &wfv1.Workflow{}
		if yaml.Unmarshal(data, wf) != nil {
			continue
		}
		fixtures["examples/"+filepath.Base(path)] = wf
	}
	return fixtures
}

func TestJSONSizeMatchesMarshal(t *testing.T) {
	for name, wf := range sizeFixtures(t) {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(wf)
			require.NoError(t, err)
			size, err := getSize(wf)
			require.NoError(t, err)
			assert.Equal(t, len(data), size)
		})
	}
}

func TestIsLargeWorkflowBoundary(t *testing.T) {
	wf := benchWorkflow(100, 0)
	data, err := json.Marshal(wf)
	require.NoError(t, err)
	size := len(data)
	for name, tc := range map[string]struct {
		limit int
		large bool
	}{
		"SizeIsLimitPlusOne":  {size - 1, true},
		"SizeIsLimit":         {size, false},
		"SizeIsLimitMinusOne": {size + 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envVarName, fmt.Sprint(tc.limit))
			large, err := IsLargeWorkflow(wf)
			require.NoError(t, err)
			assert.Equal(t, tc.large, large)
		})
	}
}

func TestJSONSizeStopsAtLimit(t *testing.T) {
	wf := benchWorkflow(3000, 0)
	full, err := jsonSize(wf, -1)
	require.NoError(t, err)

	size, err := jsonSize(wf, full)
	require.NoError(t, err)
	assert.Equal(t, full, size, "a limit the workflow fits within must not cut the count short")

	const limit = 1000
	size, err = jsonSize(wf, limit)
	require.NoError(t, err, "passing the limit is not an error")
	assert.Greater(t, size, limit)
	assert.Less(t, size, 64*1024, "the marshal must stop soon after passing the limit, not run to %d bytes", full)
}

func TestMarshalErrorPropagates(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	badWorkflow := func() *wfv1.Workflow {
		wf := benchWorkflow(10, 0)
		wf.Spec.Templates = []wfv1.Template{{
			Name:  "main",
			Steps: []wfv1.ParallelSteps{{Steps: []wfv1.WorkflowStep{{Name: "a", WithItems: []wfv1.Item{{Value: json.RawMessage("{bad")}}}}}},
		}}
		return wf
	}
	_, marshalErr := json.Marshal(badWorkflow())
	require.Error(t, marshalErr)

	t.Run("getSize", func(t *testing.T) {
		_, err := getSize(badWorkflow())
		require.EqualError(t, err, marshalErr.Error())
	})
	t.Run("IsLargeWorkflow", func(t *testing.T) {
		_, err := IsLargeWorkflow(badWorkflow())
		require.EqualError(t, err, marshalErr.Error())
	})
	t.Run("IsLargeWorkflowLimitPassedFirst", func(t *testing.T) {
		// metadata is marshalled before the bad spec and passes the limit on
		// its own, so the answer is known before the bad value is reached.
		// The count only sees what the encoder has flushed, so the
		// annotation is big enough to be flushed before the spec.
		t.Setenv(envVarName, "500")
		wf := badWorkflow()
		wf.Annotations = map[string]string{"big": strings.Repeat("x", 1024*1024)}
		large, err := IsLargeWorkflow(wf)
		require.NoError(t, err)
		assert.True(t, large)
	})
	t.Run("CompressWorkflowIfNeeded", func(t *testing.T) {
		t.Setenv(envVarName, "500")
		wf := badWorkflow()
		wf.Annotations = map[string]string{"big": strings.Repeat("x", 1024*1024)}
		nodes := wf.Status.Nodes
		err := CompressWorkflowIfNeeded(ctx, wf)
		require.EqualError(t, err, marshalErr.Error())
		assert.False(t, IsTooLargeError(err))
		assert.Equal(t, nodes, wf.Status.Nodes)
		assert.Empty(t, wf.Status.CompressedNodes)
	})
}

func TestTooLargeErrorReportsFullSize(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	t.Setenv(envVarName, "230")
	wf := &wfv1.Workflow{
		Spec: wfv1.WorkflowSpec{Entrypoint: "main"},
		Status: wfv1.WorkflowStatus{
			Nodes: wfv1.Nodes{"foo": wfv1.NodeStatus{}, "bar": wfv1.NodeStatus{}, "baz": wfv1.NodeStatus{}, "qux": wfv1.NodeStatus{}},
		},
	}
	compressed := wf.DeepCopy()
	nodeContent, err := json.Marshal(compressed.Status.Nodes)
	require.NoError(t, err)
	compressed.Status.CompressedNodes = file.CompressEncodeString(ctx, string(nodeContent))
	compressed.Status.Nodes = nil
	data, err := json.Marshal(compressed)
	require.NoError(t, err)
	require.Greater(t, len(data), 230)

	err = CompressWorkflowIfNeeded(ctx, wf)
	require.EqualError(t, err, fmt.Sprintf("workflow is longer than maximum allowed size. compressed size %d > maxSize 230", len(data)))
	assert.True(t, IsTooLargeError(err))
}
