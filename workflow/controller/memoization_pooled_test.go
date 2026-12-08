package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	memodb "github.com/argoproj/argo-workflows/v4/util/memo/db"
)

func TestPooledResultSQLMemoization(t *testing.T) {
	for _, tc := range []struct {
		name        string
		resultPhase wfv1.NodePhase
		saveErr     error
		wantPhase   wfv1.NodePhase
		wantSaves   int
	}{
		{"success", wfv1.NodeSucceeded, nil, wfv1.NodeSucceeded, 1},
		{"cache failure", wfv1.NodeSucceeded, errors.New("cache write denied"), wfv1.NodeError, 1},
		{"failed task", wfv1.NodeFailed, nil, wfv1.NodeFailed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: pooled-sql-memoized
  namespace: default
  uid: wf-uid
spec:
  entrypoint: work
  templates:
  - name: work
    pool: {}
    memoize:
      key: my-key
      maxAge: 1h
      cache:
        configMap:
          name: pooled-cache
    container:
      image: my-image
`)
			ctx, controller, dispatcher := newPooledDispatchController(t, true, wf)
			saves := 0
			controller.cacheFactory.SetQueries(ctx, &recordingMemoizationDB{
				load: func(string, string, string) (*memodb.CacheRecord, error) { return nil, nil },
				save: func(namespace, name, key, nodeID string, outputs *wfv1.Outputs, maxAge string) error {
					saves++
					assert.Equal(t, "default", namespace)
					assert.Equal(t, "pooled-cache", name)
					assert.Equal(t, "my-key", key)
					assert.Equal(t, wf.Name, nodeID)
					require.NotNil(t, outputs)
					assert.Equal(t, "hello", *outputs.Result)
					assert.Equal(t, "1h", maxAge)
					return tc.saveErr
				},
			})
			woc := reconcilePooled(ctx, t, controller, wf)
			node := mustNode(t, woc, wf.Name)
			require.NotNil(t, node.MemoizationStatus)
			assert.Equal(t, "1h", node.MemoizationStatus.MaxAge)
			claim := claimPooled(ctx, t, controller, dispatcher, wf.Namespace, node.ID)
			require.NoError(t, claim.Complete(ctx, wfv1.NodeResult{Phase: tc.resultPhase, Outputs: &wfv1.Outputs{Result: new("hello"), ExitCode: new("0")}}))
			observeResult(ctx, t, controller, dispatcher, wf.Namespace, node.ID)
			woc = reconcilePooled(ctx, t, controller, wf)
			node = mustNode(t, woc, wf.Name)
			assert.Equal(t, tc.wantPhase, node.Phase)
			assert.Equal(t, tc.wantSaves, saves)
			if tc.saveErr != nil {
				assert.Equal(t, tc.saveErr.Error(), node.Message)
			}
			_, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Get(ctx, "pooled-cache", metav1.GetOptions{})
			assert.True(t, apierr.IsNotFound(err), "SQL caching must not fall back to ConfigMaps")
		})
	}
}
