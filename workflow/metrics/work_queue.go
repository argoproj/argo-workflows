package metrics

import (
	"context"

	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/util/telemetry"
)

// Act as a metrics provider for a workqueues
var _ workqueue.MetricsProvider = &Metrics{}

// NOTE: This file implements external Kubernetes workqueue interfaces
// (workqueue.MetricsProvider, CounterMetric, GaugeMetric, HistogramMetric) which
// have fixed method signatures that cannot be modified to accept attribute parameters.
// It uses method values (closures) to capture queue names and call type-safe helpers
// internally, avoiding direct use of low-level instrument API.

type workersBusyRateLimiterWorkQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	addWorkersBusy func(ctx context.Context, val int64)
	// Evil storage of context for compatibility with legacy interface to workqueue
	//nolint:containedctx
	ctx context.Context
}

func addWorkQueueMetrics(_ context.Context, m *Metrics) error {
	instruments := []telemetry.BuiltinInstrument{
		telemetry.InstrumentWorkersBusyCount,
		telemetry.InstrumentQueueDepthGauge,
		telemetry.InstrumentQueueAddsCount,
		telemetry.InstrumentQueueLatency,
		telemetry.InstrumentQueueDuration,
		telemetry.InstrumentQueueRetries,
		telemetry.InstrumentQueueUnfinishedWork,
		telemetry.InstrumentQueueLongestRunning,
	}
	for _, inst := range instruments {
		if err := m.CreateBuiltinInstrument(inst); err != nil {
			return err
		}
	}

	if err := m.queueUnfinishedWork.register(m, telemetry.InstrumentQueueUnfinishedWork, m.ObserveQueueUnfinishedWork); err != nil {
		return err
	}
	return m.queueLongestRunning.register(m, telemetry.InstrumentQueueLongestRunning, m.ObserveQueueLongestRunning)
}

func (m *Metrics) RateLimiterWithBusyWorkers(ctx context.Context, workQueue workqueue.TypedRateLimiter[string], name string) workqueue.TypedRateLimitingInterface[string] {
	queue := workersBusyRateLimiterWorkQueue{
		TypedRateLimitingInterface: workqueue.NewTypedRateLimitingQueueWithConfig(workQueue, workqueue.TypedRateLimitingQueueConfig[string]{Name: name}),
		addWorkersBusy:             func(ctx context.Context, val int64) { m.AddWorkersBusyCount(ctx, val, name) },
		ctx:                        ctx,
	}
	queue.addWorkersBusy(ctx, 0) // Initialize worker count
	return queue
}

func (w workersBusyRateLimiterWorkQueue) Get() (string, bool) {
	item, shutdown := w.TypedRateLimitingInterface.Get()
	w.addWorkersBusy(w.ctx, 1)
	return item, shutdown
}

func (w workersBusyRateLimiterWorkQueue) Done(item string) {
	w.TypedRateLimitingInterface.Done(item)
	w.addWorkersBusy(w.ctx, -1)
}

// Shim between kubernetes queue interface and otel
type queueMetric struct {
	inc     func()
	dec     func()
	observe func(val float64)
}

func (q queueMetric) Inc() {
	if q.inc != nil {
		q.inc()
	}
}

func (q queueMetric) Dec() {
	if q.dec != nil {
		q.dec()
	}
}

func (q queueMetric) Observe(val float64) {
	if q.observe != nil {
		q.observe(val)
	}
}

// Set does nothing: the observable gauges are observableGauge series.
func (q queueMetric) Set(float64) {}

func (m *Metrics) NewDepthMetric(name string) workqueue.GaugeMetric {
	return queueMetric{
		inc: func() { m.AddQueueDepthGauge(context.Background(), 1, name) },
		dec: func() { m.AddQueueDepthGauge(context.Background(), -1, name) },
	}
}

func (m *Metrics) NewAddsMetric(name string) workqueue.CounterMetric {
	return queueMetric{
		inc: func() { m.AddQueueAddsCount(context.Background(), 1, name) },
		dec: func() { m.AddQueueAddsCount(context.Background(), -1, name) },
	}
}

func (m *Metrics) NewLatencyMetric(name string) workqueue.HistogramMetric {
	return queueMetric{
		observe: func(val float64) { m.RecordQueueLatency(context.Background(), val, name) },
	}
}

func (m *Metrics) NewWorkDurationMetric(name string) workqueue.HistogramMetric {
	return queueMetric{
		observe: func(val float64) { m.RecordQueueDuration(context.Background(), val, name) },
	}
}

func (m *Metrics) NewRetriesMetric(name string) workqueue.CounterMetric {
	return queueMetric{
		inc: func() { m.AddQueueRetries(context.Background(), 1, name) },
		dec: func() { m.AddQueueRetries(context.Background(), -1, name) },
	}
}

func (m *Metrics) NewUnfinishedWorkSecondsMetric(name string) workqueue.SettableGaugeMetric {
	return m.queueUnfinishedWork.add(name)
}

func (m *Metrics) NewLongestRunningProcessorSecondsMetric(name string) workqueue.SettableGaugeMetric {
	return m.queueLongestRunning.add(name)
}
