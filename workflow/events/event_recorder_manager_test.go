package events

import (
	"testing"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/reference"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

const aggregationWithAnnotationsEnvKey = "EVENT_AGGREGATION_WITH_ANNOTATIONS"

func TestCustomEventAggregatorFuncWithAnnotations(t *testing.T) {
	event := apiv1.Event{}
	key, msg := customEventAggregatorFuncWithAnnotations(&event)
	assert.Empty(t, key)
	assert.Empty(t, msg)

	event.Source = apiv1.EventSource{Component: "component1", Host: "host1"}
	event.InvolvedObject.Name = "name1"
	event.Message = "message1"

	key, msg = customEventAggregatorFuncWithAnnotations(&event)
	assert.Equal(t, "component1host1name1", key)
	assert.Equal(t, "message1", msg)

	// Test default behavior where annotations are not used for aggregation
	event.Annotations = map[string]string{"key1": "val1", "key2": "val2"}
	key, msg = customEventAggregatorFuncWithAnnotations(&event)
	assert.Equal(t, "component1host1name1", key)
	assert.Equal(t, "message1", msg)

	t.Setenv(aggregationWithAnnotationsEnvKey, "true")
	key, msg = customEventAggregatorFuncWithAnnotations(&event)
	assert.Equal(t, "component1host1name1val1val2", key)
	assert.Equal(t, "message1", msg)

	// Test annotations with values in different order
	t.Setenv(aggregationWithAnnotationsEnvKey, "true")
	event.Annotations = map[string]string{"key2": "val2", "key1": "val1"}
	key, msg = customEventAggregatorFuncWithAnnotations(&event)
	assert.Equal(t, "component1host1name1val1val2", key)
	assert.Equal(t, "message1", msg)
}

// TestRecorderSchemeResolvesArgoTypes guards that the recorder scheme can build an object
// reference for Argo CRDs that carry no TypeMeta, as objects returned by the typed clients do.
// The default client-go scheme cannot, which silently drops events on such objects.
func TestRecorderSchemeResolvesArgoTypes(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "x", Namespace: "argo"}
	for _, tt := range []struct {
		kind string
		obj  runtime.Object
	}{
		{"Workflow", &wfv1.Workflow{ObjectMeta: meta}},
		{"WorkflowAction", &wfv1.WorkflowAction{ObjectMeta: meta}},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			ref, err := reference.GetReference(recorderScheme, tt.obj)
			require.NoError(t, err)
			assert.Equal(t, tt.kind, ref.Kind)
		})
	}
}
