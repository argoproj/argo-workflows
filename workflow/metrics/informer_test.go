package metrics

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
)

var configMapsGVR = apiv1.SchemeGroupVersion.WithResource("configmaps")

func reserveInformerName(t *testing.T, name string) *cache.InformerName {
	t.Helper()
	informerName, err := cache.NewInformerName(name)
	require.NoError(t, err)
	t.Cleanup(informerName.Release)
	return informerName
}

func informerAttribs(name string) *attribute.Set {
	attribs := attribute.NewSet(attribute.String(telemetry.AttribInformerName, name))
	return &attribs
}

// TestInformerMetrics checks that the metrics the provider gives an informer
// update the OpenTelemetry instruments under the informer's name.
func TestInformerMetrics(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	m, te, err := CreateDefaultTestMetrics(ctx)
	require.NoError(t, err)
	name := reserveInformerName(t, "test_informer_metrics")
	id := name.WithResource(configMapsGVR)
	attribs := informerAttribs(name.Name())

	queued := m.NewQueuedItemMetric(id)
	queued.Set(3)
	depth, err := te.GetInt64GaugeValue(ctx, telemetry.InstrumentInformerQueuedItems.Name(), attribs)
	require.NoError(t, err)
	assert.Equal(t, int64(3), depth)
	queued.Set(0)
	depth, err = te.GetInt64GaugeValue(ctx, telemetry.InstrumentInformerQueuedItems.Name(), attribs)
	require.NoError(t, err)
	assert.Equal(t, int64(0), depth)

	latency := m.NewProcessingLatencyMetric(id)
	latency.Observe(0.02)
	data, err := te.GetFloat64HistogramData(ctx, telemetry.InstrumentInformerProcessingLatency.Name(), attribs)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), data.Count)
	assert.InDelta(t, 0.02, data.Sum, 0.000001)
	assert.Equal(t, []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}, data.Bounds)
}

// TestInformerMetricsFromInformer runs a real informer with the provider and
// checks client-go reports its processing under the informer's name.
func TestInformerMetricsFromInformer(t *testing.T) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	m, te, err := CreateDefaultTestMetrics(ctx)
	require.NoError(t, err)
	name := reserveInformerName(t, "test_informer_metrics_from_informer")

	watcher := watch.NewFake()
	// The fake clientset makes the informer list then watch, as the fake
	// watcher sends no initial events.
	informer := cache.NewSharedIndexInformerWithOptions(cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
		ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
			return &apiv1.ConfigMapList{
				ListMeta: metav1.ListMeta{ResourceVersion: "1"},
				Items:    []apiv1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a", ResourceVersion: "1"}}},
			}, nil
		},
		WatchFuncWithContext: func(context.Context, metav1.ListOptions) (watch.Interface, error) {
			return watcher, nil
		},
	}, fake.NewClientset()), &apiv1.ConfigMap{}, cache.SharedIndexInformerOptions{
		Identifier: name.WithResource(configMapsGVR),
		// Per informer, as the process-wide provider can only be set once.
		InformerMetricsProvider: m,
	})
	go informer.RunWithContext(ctx)
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))

	attribs := informerAttribs(name.Name())
	require.Eventually(t, func() bool {
		data, getErr := te.GetFloat64HistogramData(ctx, telemetry.InstrumentInformerProcessingLatency.Name(), attribs)
		return getErr == nil && data.Count >= 1
	}, 10*time.Second, 10*time.Millisecond)
	_, err = te.GetInt64GaugeValue(ctx, telemetry.InstrumentInformerQueuedItems.Name(), attribs)
	require.NoError(t, err, "client-go asked for the informer's queued items gauge")
}
