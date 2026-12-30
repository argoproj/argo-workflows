package event

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"

	eventpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/event"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/events"
)

type countingEventRecorderManager struct {
	calls int
}

func (m *countingEventRecorderManager) Get(context.Context, string) record.EventRecorder {
	m.calls++
	return nil
}

func TestReceiveEventCreatesRecorderOnlyWithBindings(t *testing.T) {
	binding := func(namespace string) *wfv1.WorkflowEventBinding {
		return &wfv1.WorkflowEventBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "binding", Namespace: namespace},
			Spec: wfv1.WorkflowEventBindingSpec{
				Event: wfv1.Event{Selector: "false"},
			},
		}
	}
	tests := []struct {
		name          string
		namespace     string
		bindings      []runtime.Object
		expectedCalls int
	}{
		{
			name:      "NoBindings",
			namespace: "missing",
		},
		{
			name:          "NamespacedBinding",
			namespace:     "my-ns",
			bindings:      []runtime.Object{binding("my-ns")},
			expectedCalls: 1,
		},
		{
			name:          "BroadcastBinding",
			bindings:      []runtime.Object{binding("my-ns")},
			expectedCalls: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientset := fake.NewClientset(test.bindings...)
			ctx := context.WithValue(logging.TestContext(t.Context()), auth.WfKey, clientset)
			recorders := &countingEventRecorderManager{}
			controller := NewController(ctx, instanceid.NewService(""), recorders, 1, 1, false, nil)

			response, err := controller.ReceiveEvent(ctx, &eventpkg.EventRequest{Namespace: test.namespace})

			require.NoError(t, err)
			assert.NotNil(t, response)
			assert.Equal(t, test.expectedCalls, recorders.calls)
		})
	}
}

func TestController(t *testing.T) {
	// Keep dispatch active so SyncError continues to exercise malformed payload handling.
	clientset := fake.NewClientset(&wfv1.WorkflowEventBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ignore",
			Namespace: "my-ns",
			Labels:    map[string]string{common.LabelKeyControllerInstanceID: "my-instanceid"},
		},
		Spec: wfv1.WorkflowEventBindingSpec{
			Event: wfv1.Event{Selector: "false"},
		},
	})
	ctx := context.WithValue(logging.TestContext(t.Context()), auth.WfKey, clientset)
	instanceIDService := instanceid.NewService("my-instanceid")
	eventRecorderManager := events.NewEventRecorderManagerWithLogger(fakekube.NewClientset(), logging.RequireLoggerFromContext(ctx))
	newController := func(asyncDispatch bool, excludedHeaders map[string]struct{}) *Controller {
		return NewController(ctx, instanceIDService, eventRecorderManager, 1, 1, asyncDispatch, excludedHeaders)
	}
	e1 := &eventpkg.EventRequest{Namespace: "my-ns", Payload: &wfv1.Item{}}
	e2 := &eventpkg.EventRequest{}
	t.Run("Async", func(t *testing.T) {
		s := newController(true, nil)

		_, err := s.ReceiveEvent(ctx, e1)
		require.NoError(t, err)

		assert.Len(t, s.operationQueue, 1, "one event to be processed")

		_, err = s.ReceiveEvent(ctx, e2)
		require.EqualError(t, err, "rpc error: code = Unavailable desc = operation queue full", "backpressure when queue is full")

		stopCh := make(chan struct{}, 1)
		stopCh <- struct{}{}
		s.Run(ctx, stopCh)

		assert.Empty(t, s.operationQueue, "all events were processed")
	})
	t.Run("Sync", func(t *testing.T) {
		s := newController(false, nil)

		_, err := s.ReceiveEvent(ctx, e1)
		require.NoError(t, err)
		_, err = s.ReceiveEvent(ctx, e2)
		require.NoError(t, err)
	})
	t.Run("SyncError", func(t *testing.T) {
		s := newController(false, nil)

		_, err := s.ReceiveEvent(ctx, &eventpkg.EventRequest{Namespace: "my-ns", Payload: &wfv1.Item{Value: json.RawMessage("!")}})
		require.EqualError(t, err, "rpc error: code = Internal desc = failed to create workflow template expression environment: json: error calling MarshalJSON for type *v1alpha1.Item: invalid character '!' looking for beginning of value")
	})
}
