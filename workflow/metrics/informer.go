package metrics

import (
	"context"

	"go.opentelemetry.io/otel/metric"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/util/telemetry"
)

// Act as the metrics provider for client-go's informers. Only informers built
// with a reserved name (cache.NewInformerName) publish metrics, under that name.
var _ cache.InformerMetricsProvider = &Metrics{}

// NOTE: like work_queue.go, this implements client-go interfaces with fixed
// method signatures, so the metrics capture the informer's identity and call
// the type-safe helpers.

func addInformerMetrics(_ context.Context, m *Metrics) error {
	for _, inst := range []telemetry.BuiltinInstrument{
		telemetry.InstrumentInformerQueuedItems,
		telemetry.InstrumentInformerProcessingLatency,
	} {
		if err := m.CreateBuiltinInstrument(inst); err != nil {
			return err
		}
	}
	return m.informerQueuedItems.register(m, telemetry.InstrumentInformerQueuedItems,
		func(ctx context.Context, o metric.Observer, val float64, name string) {
			m.ObserveInformerQueuedItems(ctx, o, int64(val), name)
		})
}

// client-go only asks for these metrics for informers with a reserved name.
// The controller never releases its names, so the metrics don't check
// id.Reserved() before updating, as client-go suggests for informers that stop
// while the process runs.

// NewQueuedItemMetric returns the informer_queued_items gauge of the informer id.
func (m *Metrics) NewQueuedItemMetric(id cache.InformerNameAndResource) cache.GaugeMetric {
	return m.informerQueuedItems.add(id.Name())
}

// NewProcessingLatencyMetric returns the informer_processing_latency histogram
// of the informer id.
func (m *Metrics) NewProcessingLatencyMetric(id cache.InformerNameAndResource) cache.HistogramMetric {
	name := id.Name()
	return queueMetric{
		observe: func(val float64) { m.RecordInformerProcessingLatency(context.Background(), val, name) },
	}
}

// NewStoreResourceVersionMetric publishes nothing. The store's resource
// version follows lists and bookmarks only with client-go's AtomicFIFO feature
// gate. That gate is beta: on by default, but it can be turned off, and then
// the version is just that of the last object written.
func (m *Metrics) NewStoreResourceVersionMetric(cache.InformerNameAndResource) cache.GaugeMetric {
	return queueMetric{}
}
